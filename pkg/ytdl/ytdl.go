package ytdl

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/yangtfu/podsync/pkg/feed"

	"github.com/yangtfu/podsync/pkg/model"
)

const (
	DefaultDownloadTimeout = 10 * time.Minute
	UpdatePeriod           = 24 * time.Hour
)

type PlaylistMetadataThumbnail struct {
	Id         string `json:"id"`
	Url        string `json:"url"`
	Resolution string `json:"resolution"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
}

type PlaylistMetadata struct {
	Id          string                      `json:"id"`
	Title       string                      `json:"title"`
	Description string                      `json:"description"`
	Thumbnails  []PlaylistMetadataThumbnail `json:"thumbnails"`
	Channel     string                      `json:"channel"`
	ChannelId   string                      `json:"channel_id"`
	ChannelUrl  string                      `json:"channel_url"`
	WebpageUrl  string                      `json:"webpage_url"`
}

var (
	ErrTooManyRequests = errors.New(http.StatusText(http.StatusTooManyRequests))
	// ErrInterrupted 表示 yt-dlp 是被进程退出（SIGTERM/容器重启）取消掉的，不是下载本身
	// 失败。上层据此安静跳过：不刷 ERROR、不把 episode 标记成失败，下次刷新重新排队。
	ErrInterrupted = errors.New("download interrupted by shutdown")
	// ErrPremiumOnly 表示 yt-dlp 只能拿到试看/低清流，完整内容需要充电或会员。
	// 这类视频重试也不会成功，上层把它标记成 skipped，避免每小时重复报错。
	ErrPremiumOnly = errors.New("premium or members-only video")
)

// Config is a youtube-dl related configuration
type Config struct {
	// SelfUpdate toggles self update every 24 hour
	SelfUpdate bool `toml:"self_update"`
	// Timeout in minutes for youtube-dl process to finish download
	Timeout int `toml:"timeout"`
	// CustomBinary is a custom path to youtube-dl, this allows using various youtube-dl forks.
	CustomBinary string `toml:"custom_binary"`
}

type YoutubeDl struct {
	path    string
	timeout time.Duration
	// updateLock 只在自更新时独占，下载/取元数据持读锁：多个 worker 可以并行跑
	// yt-dlp，而自更新仍会等到所有 yt-dlp 退出后再执行。
	// （原来是 Mutex 且全程持有，等于给所有下载加了把全局串行锁。）
	updateLock sync.RWMutex
}

func New(ctx context.Context, cfg Config) (*YoutubeDl, error) {
	var (
		path string
		err  error
	)

	if cfg.CustomBinary != "" {
		path = cfg.CustomBinary

		// Don't update custom youtube-dl binaries.
		log.Warnf("using custom youtube-dl binary, turning self updates off")
		cfg.SelfUpdate = false
	} else {
		path, err = exec.LookPath("yt-dlp")
		if err != nil {
			path, err = exec.LookPath("youtube-dl")
			if err != nil {
				return nil, errors.Wrap(err, "yt-dlp or youtube-dl binary not found")
			}
		}

		log.Debugf("found youtube-dl binary at %q", path)
	}

	timeout := DefaultDownloadTimeout
	if cfg.Timeout > 0 {
		timeout = time.Duration(cfg.Timeout) * time.Minute
	}

	log.Debugf("download timeout: %d min(s)", int(timeout.Minutes()))

	ytdl := &YoutubeDl{
		path:    path,
		timeout: timeout,
	}

	// Make sure youtube-dl exists
	version, err := ytdl.exec(ctx, "--version")
	if err != nil {
		return nil, errors.Wrap(err, "could not find youtube-dl")
	}

	log.Infof("using youtube-dl %s", version)

	if err := ytdl.ensureDependencies(ctx); err != nil {
		return nil, err
	}

	if cfg.SelfUpdate {
		// Do initial blocking update at launch
		if err := ytdl.Update(ctx); err != nil {
			log.WithError(err).Error("failed to update youtube-dl")
		}

		go func() {
			for {
				time.Sleep(UpdatePeriod)

				if err := ytdl.Update(context.Background()); err != nil {
					log.WithError(err).Error("update failed")
				}
			}
		}()
	}

	return ytdl, nil
}

func (dl *YoutubeDl) ensureDependencies(ctx context.Context) error {
	found := false

	if path, err := exec.LookPath("ffmpeg"); err == nil {
		found = true

		output, err := exec.CommandContext(ctx, path, "-version").CombinedOutput()
		if err != nil {
			return errors.Wrap(err, "could not get ffmpeg version")
		}

		log.Info("found ffmpeg")
		log.Debugf("ffmpeg version: %s", output)
	}

	if path, err := exec.LookPath("avconv"); err == nil {
		found = true

		output, err := exec.CommandContext(ctx, path, "-version").CombinedOutput()
		if err != nil {
			return errors.Wrap(err, "could not get avconv version")
		}

		log.Info("found avconv")
		log.Debugf("avconv version: %s", output)
	}

	if !found {
		return errors.New("either ffmpeg or avconv required to run Podsync")
	}

	return nil
}

func (dl *YoutubeDl) Update(ctx context.Context) error {
	dl.updateLock.Lock()
	defer dl.updateLock.Unlock()

	log.Info("updating youtube-dl")
	output, err := dl.exec(ctx, "--update", "--verbose")
	if err != nil {
		log.WithError(err).Error(output)
		return errors.Wrap(err, "failed to self update youtube-dl")
	}

	log.Info(output)
	return nil
}

func (dl *YoutubeDl) PlaylistMetadata(ctx context.Context, url string) (metadata PlaylistMetadata, err error) {
	log.Debug("getting playlist metadata for: ", url)
	args := []string{
		"--playlist-items", "0",
		"-J",            // JSON output
		"-q",            // quiet mode
		"--no-warnings", // suppress warnings
		url,
	}
	dl.updateLock.RLock()
	defer dl.updateLock.RUnlock()
	output, err := dl.exec(ctx, args...)
	if err != nil {
		// 进程正在退出（容器重启/收到 SIGTERM）：yt-dlp 被取消不是失败，别刷 ERROR。
		if err == ErrInterrupted {
			return PlaylistMetadata{}, ErrInterrupted
		}

		// YouTube might block host with HTTP Error 429: Too Many Requests
		if strings.Contains(output, "HTTP Error 429") {
			return PlaylistMetadata{}, ErrTooManyRequests
		}

		summary := summarizeYtDlpError(output)
		log.WithError(err).Errorf("youtube-dl metadata failed: %s", summary)
		log.Debug(output)
		return PlaylistMetadata{}, errors.New(summary)
	}

	var playlistMetadata PlaylistMetadata
	json.Unmarshal([]byte(output), &playlistMetadata)
	return playlistMetadata, nil
}

func (dl *YoutubeDl) Download(ctx context.Context, feedConfig *feed.Config, episode *model.Episode) (r io.ReadCloser, err error) {
	tmpDir, err := os.MkdirTemp("", "podsync-")
	if err != nil {
		return nil, errors.Wrap(err, "failed to get temp dir for download")
	}

	defer func() {
		if err != nil {
			err1 := os.RemoveAll(tmpDir)
			if err1 != nil {
				log.Errorf("could not remove temp dir: %v", err1)
			}
		}
	}()

	// filePath with YoutubeDl template format
	filePath := filepath.Join(tmpDir, "media.%(ext)s")

	if feedConfig.OriginalAudio {
		filePath = filepath.Join(tmpDir, "media.raw")
	}
	args := buildArgs(feedConfig, episode, filePath)

	dl.updateLock.RLock()
	defer dl.updateLock.RUnlock()

	timeout := dl.timeout
	if feedConfig.Provider == model.ProviderRSS && timeout == DefaultDownloadTimeout {
		// Long podcasts on slow CDNs often need more than ten minutes.
		timeout = time.Hour
	}
	output, err := dl.execTimeout(ctx, timeout, args...)
	if err != nil {
		// 进程正在退出：安静放弃这一次下载（临时目录由上面的 defer 清掉），
		// episode 状态保持不变，下次刷新重新排队。
		if err == ErrInterrupted {
			log.WithField("episode_id", episode.ID).Info("download interrupted, aborting")
			return nil, ErrInterrupted
		}

		// 充电/会员专属视频：yt-dlp 只能拿到试看流，重试不会成功。安静地返回
		// 一个专用错误，由 updater 标记成 skipped 并输出一行黄色提示。
		if isPremiumOnly(output) {
			log.WithField("episode_id", episode.ID).Debug(output)
			return nil, ErrPremiumOnly
		}

		// YouTube might block host with HTTP Error 429: Too Many Requests
		if strings.Contains(output, "HTTP Error 429") {
			return nil, ErrTooManyRequests
		}

		summary := summarizeYtDlpError(output)
		log.WithError(err).WithField("episode_id", episode.ID).Errorf("youtube-dl failed: %s", summary)
		log.Debug(output)

		return nil, errors.New(summary)
	}

	ext := "mp4"
	if feedConfig.Format == model.FormatAudio {
		ext = "mp3"
	}
	if feedConfig.Format == model.FormatCustom {
		ext = feedConfig.CustomFormat.Extension
	}

	// filePath now with the final extension
	if !feedConfig.OriginalAudio {
		filePath = filepath.Join(tmpDir, "media."+ext)
	}
	f, err := os.Open(filePath)
	if err != nil {
		return nil, errors.Wrap(err, "failed to open downloaded file")
	}

	return &tempFile{File: f, dir: tmpDir}, nil
}

func (dl *YoutubeDl) exec(ctx context.Context, args ...string) (string, error) {
	return dl.execTimeout(ctx, dl.timeout, args...)
}

func (dl *YoutubeDl) execTimeout(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	progress, _ := ctx.Value(progressKey{}).(progressFunc)
	if progress != nil {
		args = append([]string{"--newline", "--progress", "--progress-delta", "1", "--progress-template", "download:podsync-progress %(progress.downloaded_bytes)s %(progress.total_bytes)s %(progress.total_bytes_estimate)s"}, args...)
	}
	cmd := exec.CommandContext(ctx, dl.path, args...)
	var buf bytes.Buffer
	var outputWriter io.Writer = &buf
	if progress != nil {
		outputWriter = io.MultiWriter(&buf, &progressWriter{emit: progress})
	}
	cmd.Stdout, cmd.Stderr = outputWriter, outputWriter
	err := cmd.Run()
	output := buf.Bytes()
	if err != nil {
		// 父 ctx 被取消 = 进程正在退出，此时 exec 会直接杀掉 yt-dlp（signal: killed）。
		// 这不是下载失败，单独归类，交给上层安静跳过。
		if ctx.Err() == context.Canceled {
			return string(output), ErrInterrupted
		}

		return string(output), errors.Wrap(err, "failed to execute youtube-dl")
	}

	return string(output), nil
}

// isPremiumOnly reports whether yt-dlp failed because the media needs a paid
// membership. Bilibili calls these 充电专属 (upower-exclusive) videos; YouTube
// calls them members-only. Both produce a full extractor log, so match a few
// stable phrases instead of the whole output.
func isPremiumOnly(output string) bool {
	lower := strings.ToLower(output)

	for _, phrase := range []string{
		"you have to become a premium member",
		"available to this channel's members",
		"members-only",
		"join this channel",
		"upower",
		"充电专属",
		"充电视频",
		"大会员专享",
		"会员专享",
		"仅限会员",
	} {
		if strings.Contains(lower, strings.ToLower(phrase)) {
			return true
		}
	}

	return false
}

// summarizeYtDlpError turns yt-dlp's multi-line output into a single readable
// line. The full output still goes to debug for troubleshooting.
func summarizeYtDlpError(output string) string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, "ERROR:") {
			return truncateText(line, 500)
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			return truncateText(line, 500)
		}
	}
	return "unknown yt-dlp error"
}

func truncateText(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "..."
}

func buildArgs(feedConfig *feed.Config, episode *model.Episode, outputFilePath string) []string {
	var args []string

	switch feedConfig.Format {
	case model.FormatVideo:
		// Video, mp4, high by default

		format := "bestvideo[ext=mp4][vcodec^=avc1]+bestaudio[ext=m4a]/best[ext=mp4][vcodec^=avc1]/best[ext=mp4]/best"

		if feedConfig.Quality == model.QualityLow {
			format = "worstvideo[ext=mp4][vcodec^=avc1]+worstaudio[ext=m4a]/worst[ext=mp4][vcodec^=avc1]/worst[ext=mp4]/worst"
		} else if feedConfig.Quality == model.QualityHigh && feedConfig.MaxHeight > 0 {
			format = fmt.Sprintf("bestvideo[height<=%d][ext=mp4][vcodec^=avc1]+bestaudio[ext=m4a]/best[height<=%d][ext=mp4][vcodec^=avc1]/best[ext=mp4]/best", feedConfig.MaxHeight, feedConfig.MaxHeight)
		}

		args = append(args, "--format", format)

	case model.FormatAudio:
		// Audio, mp3, high by default
		format := "bestaudio"
		if feedConfig.Quality == model.QualityLow {
			format = "worstaudio"
		}

		if feedConfig.Provider == model.ProviderRSS {
			// Direct enclosures may lack codec metadata.
			format += "/best"
			args = append(args, "--no-playlist")
		}
		if !feedConfig.OriginalAudio {
			args = append(args, "--extract-audio", "--audio-format", "mp3")
		}
		args = append(args, "--format", format)

	default:
		args = append(args, "--audio-format", feedConfig.CustomFormat.Extension, "--format", feedConfig.CustomFormat.YouTubeDLFormat)
	}

	// Insert additional per-feed youtube-dl arguments
	args = append(args, feedConfig.YouTubeDLArgs...)

	args = append(args, "--output", outputFilePath, episode.VideoURL)
	return args
}

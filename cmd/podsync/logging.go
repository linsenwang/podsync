package main

import (
	"bytes"
	"fmt"
	"strings"

	log "github.com/sirupsen/logrus"

	"github.com/yangtfu/podsync/services/update"
)

// Whole-line highlights for entries flagged with update.FieldHighlight. The
// colour carries meaning: provider colour for new episodes, green for a finished
// download, yellow for a skipped/failed episode.
const (
	colorReset = "\x1b[0m"

	highlightYouTube  = "\x1b[41;97m" // red
	highlightBilibili = "\x1b[45;97m" // magenta
	highlightRSS      = "\x1b[46;30m" // cyan
	highlightDefault  = "\x1b[44;97m" // blue
	highlightSuccess  = "\x1b[42;30m" // green
	highlightWarning  = "\x1b[43;30m" // yellow

	levelError = "\x1b[31m" // red
	levelWarn  = "\x1b[33m" // yellow
)

// lineHighlightFormatter renders flagged entries with the background colour
// spanning the complete line (time, level, message and fields) so they are easy to
// spot while scrolling, and delegates everything else to inner unchanged.
type lineHighlightFormatter struct {
	inner log.Formatter
}

func (f *lineHighlightFormatter) Format(entry *log.Entry) ([]byte, error) {
	color := highlightColor(entry)
	if color == "" {
		color = levelColor(entry.Level)
	}
	if color == "" {
		return f.inner.Format(entry)
	}

	// Hide the marker field itself.
	clean := *entry
	clean.Data = make(log.Fields, len(entry.Data))
	for key, value := range entry.Data {
		if key != update.FieldHighlight {
			clean.Data[key] = value
		}
	}

	line, err := f.inner.Format(&clean)
	if err != nil {
		return nil, err
	}

	var out bytes.Buffer
	out.WriteString(color)
	out.Write(bytes.TrimRight(line, "\n"))
	out.WriteString(colorReset)
	out.WriteByte('\n')
	return out.Bytes(), nil
}

func highlightColor(entry *log.Entry) string {
	raw, ok := entry.Data[update.FieldHighlight]
	if !ok {
		return ""
	}

	kind := update.HighlightUpdate
	switch value := raw.(type) {
	case string:
		kind = value
	case bool:
		if !value {
			return ""
		}
	}

	switch kind {
	case update.HighlightSuccess:
		return highlightSuccess
	case update.HighlightWarning:
		return highlightWarning
	}

	switch strings.ToLower(fmt.Sprint(entry.Data["provider"])) {
	case "youtube":
		return highlightYouTube
	case "bilibili":
		return highlightBilibili
	case "rss":
		return highlightRSS
	default:
		return highlightDefault
	}
}

// levelColor makes unflagged errors and warnings stand out with foreground colour.
func levelColor(level log.Level) string {
	switch level {
	case log.ErrorLevel, log.FatalLevel, log.PanicLevel:
		return levelError
	case log.WarnLevel:
		return levelWarn
	default:
		return ""
	}
}

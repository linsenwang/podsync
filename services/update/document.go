package update

import (
	"io"
	"strings"
	"time"

	"github.com/yangtfu/podsync/pkg/fs"
)

// Keep local validators stable across empty polling cycles. Only the generator's
// channel timestamps may differ. Never ignore upstream or episode publication dates.
func unchangedDocument(local *fs.Local, name, doc string, syntheticPubDate bool) bool {
	f, err := local.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() != int64(len(doc)) {
		return false
	}
	var buf strings.Builder
	buf.Grow(len(doc))
	if _, err := io.CopyN(&buf, f, info.Size()); err != nil {
		return false
	}
	old := buf.String()
	if strings.HasSuffix(name, ".opml") {
		return old == doc
	}
	tags := []string{"lastBuildDate"}
	if syntheticPubDate {
		tags = append(tags, "pubDate")
	}
	var previousBuild string
	for _, tag := range tags {
		open := "<" + tag + ">"
		before, rest, ok := strings.Cut(doc, open)
		if !ok || !strings.HasPrefix(old, before+open) {
			return false
		}
		old = old[len(before)+len(open):]
		date, tail, ok := strings.Cut(old, "</"+tag+">")
		if !ok {
			return false
		}
		if _, err := time.Parse(time.RFC1123Z, date); err != nil {
			return false
		}
		// A missing upstream publication date may follow a real one.
		// Only skip the old value if it too matched the build time.
		if tag == "pubDate" && date != previousBuild {
			return false
		}
		previousBuild = date
		_, doc, ok = strings.Cut(rest, "</"+tag+">")
		if !ok {
			return false
		}
		old = tail
	}
	return old == doc
}

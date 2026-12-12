package ytdl

import (
	"context"
	"strconv"
	"strings"
)

type progressKey struct{}
type progressFunc func(int64, int64)

func WithProgress(ctx context.Context, fn progressFunc) context.Context {
	return context.WithValue(ctx, progressKey{}, fn)
}

type progressWriter struct {
	pending string
	emit    progressFunc
}

func (w *progressWriter) Write(b []byte) (int, error) {
	w.pending += string(b)
	for {
		line, rest, ok := strings.Cut(w.pending, "\n")
		if !ok {
			break
		}
		w.pending = rest
		if !strings.HasPrefix(line, "podsync-progress ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 4 {
			continue
		}
		n, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		total, _ := strconv.ParseInt(fields[2], 10, 64)
		if total <= 0 {
			total, _ = strconv.ParseInt(fields[3], 10, 64)
		}
		w.emit(n, total)
	}
	if len(w.pending) > 4096 {
		w.pending = ""
	}
	return len(b), nil
}

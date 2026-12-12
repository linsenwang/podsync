package main

import (
	"testing"

	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"

	"github.com/yangtfu/podsync/services/update"
)

func TestHighlightColor(t *testing.T) {
	tests := []struct {
		name string
		data log.Fields
		want string
	}{
		{
			name: "youtube update",
			data: log.Fields{update.FieldHighlight: update.HighlightUpdate, "provider": "youtube"},
			want: highlightYouTube,
		},
		{
			name: "bilibili update",
			data: log.Fields{update.FieldHighlight: update.HighlightUpdate, "provider": "bilibili"},
			want: highlightBilibili,
		},
		{
			name: "success",
			data: log.Fields{update.FieldHighlight: update.HighlightSuccess, "provider": "bilibili"},
			want: highlightSuccess,
		},
		{
			name: "warning",
			data: log.Fields{update.FieldHighlight: update.HighlightWarning, "provider": "youtube"},
			want: highlightWarning,
		},
		{
			name: "unflagged",
			data: log.Fields{"provider": "youtube"},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, highlightColor(&log.Entry{Data: tt.data}))
		})
	}
}

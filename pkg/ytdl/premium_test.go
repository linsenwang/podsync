package ytdl

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsPremiumOnly(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   bool
	}{
		{
			name: "bilibili premium formats",
			output: `[BiliBili] Format(s) 1080P 高码率, 1080P 高清 are missing; you have to become a premium member to download them.
ERROR: [BiliBili] BV13QHA6DEZ2: Requested format is not available.`,
			want: true,
		},
		{
			name:   "bilibili charging video",
			output: `ERROR: [BiliBili] BV1xx: 该视频为充电专属视频`,
			want:   true,
		},
		{
			name:   "youtube members only",
			output: `ERROR: [youtube] xyz: Join this channel to get access to members-only content`,
			want:   true,
		},
		{
			name:   "ordinary failure",
			output: `ERROR: [youtube] xyz: Video unavailable`,
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isPremiumOnly(tt.output))
		})
	}
}

func TestSummarizeYtDlpError(t *testing.T) {
	output := "[BiliBili] Extracting URL\n[BiliBili] Downloading webpage\nERROR: [BiliBili] BV1xx: Requested format is not available\n"
	assert.Equal(t, "ERROR: [BiliBili] BV1xx: Requested format is not available", summarizeYtDlpError(output))
}

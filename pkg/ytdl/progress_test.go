package ytdl

import "testing"

func TestProgressStream(t *testing.T) {
	var got [][2]int64
	w := progressWriter{emit: func(n, total int64) { got = append(got, [2]int64{n, total}) }}
	for _, s := range []string{"noise\npodsync-prog", "ress 42 NA 100\npodsync-progress 100 100 NA\r\npodsync-progress NA NA NA\n"} {
		_, _ = w.Write([]byte(s))
	}
	if len(got) != 2 || got[0] != [2]int64{42, 100} || got[1] != [2]int64{100, 100} {
		t.Fatal(got)
	}
}

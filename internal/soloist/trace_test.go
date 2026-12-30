package soloist

import "testing"

func TestParseTraceLine(t *testing.T) {
	var st PlaybackState
	st.Volume = -1
	line := `{"event":"playback","data":{"state":"playing","volume":65,"position_ms":12000,"track":{"name":"Test Song","artists":[{"name":"Artist A"},{"name":"Artist B"}],"album":{"name":"Album X"},"duration_ms":210000}}}`
	if !ParseTraceLine(line, &st) {
		t.Fatal("expected state change")
	}
	if !st.Playing || st.Paused || st.Volume != 65 || st.Title != "Test Song" || st.Artist != "Artist A, Artist B" || st.Album != "Album X" || st.DurationMs != 210000 {
		t.Fatalf("unexpected state: %+v", st)
	}
	if got := st.NowPlayingText(); got != "Artist A, Artist B — Test Song" {
		t.Fatalf("NowPlayingText = %q", got)
	}
}

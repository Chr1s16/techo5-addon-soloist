package soloist

import (
	"encoding/json"
	"strings"
)

// PlaybackState holds the latest playback state parsed from "soloist ctl trace".
type PlaybackState struct {
	Playing    bool
	Paused     bool
	Title      string
	Artist     string
	Album      string
	DurationMs int64
	PositionMs int64
	Volume     int // -1 when unknown
	Active     bool
}

func (p PlaybackState) NowPlayingText() string {
	if !p.Playing && !p.Paused {
		return "Idle"
	}
	if p.Title == "" {
		if p.Playing {
			return "Playing"
		}
		return "Paused"
	}
	if p.Artist != "" {
		return p.Artist + " — " + p.Title
	}
	return p.Title
}

// ParseTraceLine updates st from a single JSON line emitted by "soloist ctl trace".
// Returns true if st changed in a meaningful way.
func ParseTraceLine(line string, st *PlaybackState) bool {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "{") {
		return false
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		return false
	}

	prev := *st

	// Handle both flat and nested Soloist WS event shapes (e.g. {"event":"...", "data":{...}} or flat).
	evType, _ := raw["event"].(string)
	if evType == "" {
		evType, _ = raw["type"].(string)
	}
	obj := raw
	if d, ok := raw["data"].(map[string]any); ok {
		obj = d
	}

	if s, ok := obj["state"].(string); ok {
		switch strings.ToLower(s) {
		case "playing":
			st.Playing = true
			st.Paused = false
			st.Active = true
		case "paused":
			st.Playing = false
			st.Paused = true
			st.Active = true
		case "stopped", "idle", "inactive":
			st.Playing = false
			st.Paused = false
		}
	}
	if p, ok := obj["is_playing"].(bool); ok {
		st.Playing = p
		st.Paused = !p && st.Title != ""
	}
	if active, ok := obj["active"].(bool); ok {
		st.Active = active
		if !active {
			st.Playing = false
			st.Paused = false
		}
	}
	if v, ok := numInt(obj["volume"]); ok && v >= 0 && v <= 100 {
		st.Volume = v
	}
	if pos, ok := numInt64(obj["position_ms"]); ok {
		st.PositionMs = pos
	}
	if dur, ok := numInt64(obj["duration_ms"]); ok {
		st.DurationMs = dur
	}

	// Track metadata (nested under "track" or "item" or top-level)
	track := obj
	if t, ok := obj["track"].(map[string]any); ok {
		track = t
	} else if t, ok := obj["item"].(map[string]any); ok {
		track = t
	}
	if name, ok := track["name"].(string); ok && name != "" {
		st.Title = name
	} else if title, ok := track["title"].(string); ok && title != "" {
		st.Title = title
	}
	if artist, ok := track["artist"].(string); ok && artist != "" {
		st.Artist = artist
	} else if artists, ok := track["artists"].([]any); ok && len(artists) > 0 {
		var names []string
		for _, a := range artists {
			switch v := a.(type) {
			case string:
				if v != "" {
					names = append(names, v)
				}
			case map[string]any:
				if n, ok := v["name"].(string); ok && n != "" {
					names = append(names, n)
				}
			}
		}
		if len(names) > 0 {
			st.Artist = strings.Join(names, ", ")
		}
	}
	if album, ok := track["album"].(string); ok && album != "" {
		st.Album = album
	} else if albumObj, ok := track["album"].(map[string]any); ok {
		if n, ok := albumObj["name"].(string); ok && n != "" {
			st.Album = n
		}
	}
	if dur, ok := numInt64(track["duration_ms"]); ok {
		st.DurationMs = dur
	}

	switch strings.ToLower(evType) {
	case "inactive", "session_disconnected":
		st.Playing = false
		st.Paused = false
		st.Active = false
	}

	return *st != prev
}

func numInt(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		return int(x + 0.5), true
	case int:
		return x, true
	default:
		return 0, false
	}
}

func numInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		return int64(x), true
	case int64:
		return x, true
	default:
		return 0, false
	}
}

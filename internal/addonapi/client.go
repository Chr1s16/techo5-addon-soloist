// Package addonapi implements a zero-dependency client for TECHO5's Add-on API v1.
package addonapi

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	Version    = 1
	EnvSocket  = "TECHO5_ADDON_API"
	EnvBin     = "TECHO5_ADDON_BIN"
	EnvState   = "TECHO5_ADDON_STATE"
	EnvTmp     = "TECHO5_ADDON_TMP"
	maxFrame   = 64 * 1024
)

var ErrClosed = errors.New("addonapi: connection closed")

type Device struct {
	Family string `json:"family"`
	Board  string `json:"board,omitempty"`
	Name   string `json:"name,omitempty"`
}

type Welcome struct {
	API          int            `json:"api"`
	Addon        string         `json:"addon"`
	Capabilities []string       `json:"capabilities"`
	Device       Device         `json:"device"`
	Settings     map[string]any `json:"settings,omitempty"`
}

type Request struct {
	ID   uint64 `json:"id"`
	Op   string `json:"op"`
	Args any    `json:"args,omitempty"`
}

type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *APIError) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

type Response struct {
	ID     uint64          `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *APIError       `json:"error,omitempty"`
}

type Event struct {
	Event string          `json:"event"`
	Data  json.RawMessage `json:"data,omitempty"`
}

func (e Event) Decode(dst any) error {
	if len(e.Data) == 0 {
		return nil
	}
	return json.Unmarshal(e.Data, dst)
}

type AudioState struct {
	Held    bool `json:"held"`
	DelayMs int  `json:"delay_ms,omitempty"`
}

type DeviceState struct {
	Muted        bool    `json:"muted"`
	Volume       float64 `json:"volume"`
	SpeakerMuted bool    `json:"speaker_muted"`
}

type NowPlaying struct {
	Source   string  `json:"source,omitempty"`
	Title    string  `json:"title,omitempty"`
	Artist   string  `json:"artist,omitempty"`
	Album    string  `json:"album,omitempty"`
	Playing  bool    `json:"playing,omitempty"`
	Position float64 `json:"position,omitempty"`
	Duration float64 `json:"duration,omitempty"`
}

type TransportEvent struct {
	Call    uint64 `json:"call"`
	Command string `json:"command"`
}

type SettingsEvent struct {
	Call   uint64         `json:"call,omitempty"`
	Values map[string]any `json:"values"`
}

type EntityCommandEvent struct {
	ID    string `json:"id"`
	State any    `json:"state,omitempty"`
	Press bool   `json:"press,omitempty"`
}

type CommandEvent struct {
	Call    uint64         `json:"call,omitempty"`
	Command string         `json:"command"`
	Args    map[string]any `json:"args,omitempty"`
	From    string         `json:"from,omitempty"`
}

type Client struct {
	sockPath string
	conn     net.Conn
	welcome  Welcome

	wmu     sync.Mutex
	mu      sync.Mutex
	nextID  uint64
	pending map[uint64]chan Response
	err     error
	ended   sync.Once

	events chan Event
	done   chan struct{}
}

func Dial(ctx context.Context, path string) (*Client, error) {
	if path == "" {
		path = os.Getenv(EnvSocket)
	}
	if path == "" {
		return nil, fmt.Errorf("addonapi: %s is not set", EnvSocket)
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	c := &Client{
		sockPath: path,
		conn:     conn,
		pending:  make(map[uint64]chan Response),
		events:   make(chan Event, 64),
		done:     make(chan struct{}),
	}
	go c.readLoop()

	var w Welcome
	if err := c.Call(ctx, "hello", map[string]int{"api": Version}, &w); err != nil {
		c.Close()
		return nil, err
	}
	c.welcome = w
	return c, nil
}

func (c *Client) Welcome() Welcome       { return c.welcome }
func (c *Client) Events() <-chan Event   { return c.events }
func (c *Client) Done() <-chan struct{}  { return c.done }
func (c *Client) AudioSocketPath() string { return filepath.Join(filepath.Dir(c.sockPath), "audio.sock") }

func (c *Client) Close() error {
	c.end(ErrClosed)
	return c.conn.Close()
}

func (c *Client) end(err error) {
	c.ended.Do(func() {
		c.mu.Lock()
		c.err = err
		for id, ch := range c.pending {
			close(ch)
			delete(c.pending, id)
		}
		c.mu.Unlock()
		close(c.done)
	})
}

func (c *Client) writeFrame(v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(body) > maxFrame {
		return fmt.Errorf("addonapi: frame too large (%d bytes)", len(body))
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(body)))
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if _, err := c.conn.Write(hdr[:]); err != nil {
		return err
	}
	_, err = c.conn.Write(body)
	return err
}

func (c *Client) readLoop() {
	var hdr [4]byte
	for {
		if _, err := io.ReadFull(c.conn, hdr[:]); err != nil {
			c.end(err)
			return
		}
		n := binary.BigEndian.Uint32(hdr[:])
		if n == 0 || n > 512*1024 {
			c.end(fmt.Errorf("addonapi: invalid frame size %d", n))
			return
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(c.conn, buf); err != nil {
			c.end(err)
			return
		}

		// Distinguish response (has "id") vs event (has "event")
		var probe struct {
			ID    uint64 `json:"id"`
			Event string `json:"event"`
		}
		if err := json.Unmarshal(buf, &probe); err != nil {
			continue
		}
		if probe.Event != "" {
			var ev Event
			if json.Unmarshal(buf, &ev) == nil {
				select {
				case c.events <- ev:
				case <-c.done:
					return
				}
			}
			continue
		}
		var resp Response
		if json.Unmarshal(buf, &resp) == nil {
			c.mu.Lock()
			ch := c.pending[resp.ID]
			delete(c.pending, resp.ID)
			c.mu.Unlock()
			if ch != nil {
				ch <- resp
				close(ch)
			}
		}
	}
}

func (c *Client) Call(ctx context.Context, op string, args any, out any) error {
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return err
	}
	c.nextID++
	id := c.nextID
	ch := make(chan Response, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	if err := c.writeFrame(Request{ID: id, Op: op, Args: args}); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			return ErrClosed
		}
		if !resp.OK {
			if resp.Error != nil {
				return resp.Error
			}
			return errors.New("addonapi: request refused")
		}
		if out != nil && len(resp.Result) > 0 {
			return json.Unmarshal(resp.Result, out)
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return ctx.Err()
	case <-c.done:
		return ErrClosed
	}
}

func (c *Client) EntitySet(ctx context.Context, id string, state any) error {
	tctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	return c.Call(tctx, "entity.set", map[string]any{"id": id, "state": state}, nil)
}

func (c *Client) SettingsReply(ctx context.Context, call uint64, ok bool, text string) error {
	tctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	args := map[string]any{"call": call, "ok": ok}
	if text != "" {
		args["text"] = text
	}
	return c.Call(tctx, "settings.reply", args, nil)
}

func (c *Client) CommandReply(ctx context.Context, call uint64, ok bool, text string) error {
	tctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	args := map[string]any{"call": call, "ok": ok}
	if text != "" {
		args["text"] = text
	}
	return c.Call(tctx, "command.reply", args, nil)
}

func (c *Client) NowPlayingSet(ctx context.Context, np NowPlaying) error {
	tctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	return c.Call(tctx, "nowplaying.set", np, nil)
}

func (c *Client) TransportReply(ctx context.Context, call uint64, ok bool) error {
	tctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	return c.Call(tctx, "transport.reply", map[string]any{"call": call, "ok": ok}, nil)
}

func (c *Client) SetVolume(ctx context.Context, percent int) error {
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	tctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	return c.Call(tctx, "volume.set", map[string]any{"level": percent}, nil)
}

func (c *Client) DeviceStatus(ctx context.Context) (DeviceState, error) {
	tctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	var st DeviceState
	err := c.Call(tctx, "device.status", nil, &st)
	return st, err
}

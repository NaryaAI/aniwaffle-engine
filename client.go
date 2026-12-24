package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"
)

const (
	version    = "0.1.1"
	userAgent  = "aniwaffle-voicevox/" + version
	clientName = "voicevox/" + version // sent as X-Aniwaffle-Client
	mono       = "waffle:0.1-preview"
	flash      = "waffle:0.1-flash-preview"
	cacheLimit = 500 << 20 // bytes of finished lines kept on disk
)

// apiError is a problem to show to the user. status and code come from the API.
type apiError struct {
	status       int
	code, detail string
}

func (e *apiError) Error() string { return e.code + ": " + e.detail }

type client struct {
	base     string
	key      func() string
	cacheDir string
	http     http.Client
	slots    chan struct{} // the editor exports every line at once; Free allows 3 requests at a time
	mu       sync.Mutex
	busy     map[string]*sync.Mutex
	unsure   map[string]string // line ID to the Idempotency-Key of a request that got no answer
}

func newClient(base, cacheDir string, key func() string) *client {
	return &client{base: base, key: key, cacheDir: cacheDir, http: http.Client{Timeout: 3 * time.Minute, Transport: newTransport(3 * time.Second)},
		slots: make(chan struct{}, 2), busy: map[string]*sync.Mutex{}, unsure: map[string]string{}}
}

// newTransport notices a lost network quickly without limiting how long an answer may take.
// When nothing has arrived for the time patience, it pings the server. A server that is only
// slow answers the ping. If no answer comes for patience again, the connection is dropped.
func newTransport(patience time.Duration) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: patience}).DialContext
	t.TLSHandshakeTimeout = patience
	t.HTTP2 = &http.HTTP2Config{SendPingTimeout: patience, PingTimeout: patience}
	return t
}

// send tries once more on a new connection if a kept one turns out to be dead before any answer.
// Both tries carry the same Idempotency-Key, so the line is charged once.
func (c *client) send(req *http.Request) (*http.Response, error) {
	kept := false
	trace := &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { kept = i.Reused }}
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
	res, err := c.http.Do(req)
	if err == nil || !kept || req.Context().Err() != nil {
		return res, err
	}
	c.http.CloseIdleConnections()
	if req.Body, err = req.GetBody(); err != nil {
		return nil, err
	}
	return c.http.Do(req)
}

func (c *client) do(ctx context.Context, method, path, key, once string, body []byte) ([]byte, http.Header, error) {
	if key == "" {
		return nil, nil, &apiError{401, "no_key", "No API key is set."}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("X-Aniwaffle-Client", clientName)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", once)
	}
	res, err := c.send(req)
	if err != nil {
		return nil, nil, &apiError{502, "network", "Could not reach aniwaffle.com."}
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, nil, &apiError{502, "network", "The connection to aniwaffle.com was cut."}
	}
	if res.StatusCode != 200 {
		e := &apiError{status: res.StatusCode, code: "http_" + strconv.Itoa(res.StatusCode)}
		var parsed struct{ Code, Detail string }
		if json.Unmarshal(data, &parsed) == nil && parsed.Code != "" {
			e.code, e.detail = parsed.Code, parsed.Detail
		}
		return nil, res.Header, e
	}
	return data, res.Header, nil
}

func (c *client) voices(ctx context.Context, key string) ([]Voice, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	data, _, err := c.do(ctx, "GET", "/v1/voices", key, "", nil)
	if err != nil {
		return nil, err
	}
	var out struct{ Voices []Voice }
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, &apiError{502, "bad_response", "The voice list could not be read."}
	}
	return out.Voices, nil
}

// speech returns 16-bit mono PCM. The same line, voice, model and rate is generated once and then read from disk.
func (c *client) speech(text, voice, model string, rate int) ([]byte, error) {
	id := fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%q %q %q %d", text, voice, model, rate)))
	c.mu.Lock()
	lock := c.busy[id]
	if lock == nil {
		lock = &sync.Mutex{}
		c.busy[id] = lock
	}
	c.mu.Unlock()
	lock.Lock() // a second request for the same line waits for the first one
	defer lock.Unlock()

	file := filepath.Join(c.cacheDir, id+".pcm")
	if pcm, err := os.ReadFile(file); err == nil {
		now := time.Now()
		os.Chtimes(file, now, now)
		log.Print("played a saved line, no credits used")
		return pcm, nil
	}

	body, _ := json.Marshal(map[string]any{"text": text, "voice_id": voice, "model": model,
		"output_format": fmt.Sprintf("pcm_%d", rate), "realtime": true})
	c.slots <- struct{}{}
	defer func() { <-c.slots }()
	c.mu.Lock()
	once := c.unsure[id]
	delete(c.unsure, id)
	c.mu.Unlock()
	if once == "" {
		once = rand.Text()
	}
	for try := 0; ; try++ {
		// Not tied to the caller: a line that was paid for is saved even if the caller has gone.
		pcm, header, err := c.do(context.Background(), "POST", "/v1/tts", c.key(), once, body)
		e, failed := err.(*apiError)
		if failed && e.code == "network" {
			// The line may be finished and paid for. The next play asks for the same result.
			c.mu.Lock()
			c.unsure[id] = once
			c.mu.Unlock()
			return nil, err
		}
		running := failed && e.code == "idempotency_in_progress"
		gone := failed && e.code == "idempotency_result_unavailable"
		if (running || gone || failed && e.status == 429) && try < 5 {
			if !running {
				once = rand.Text() // only a request that is still running keeps its key
			}
			if !gone {
				wait, _ := strconv.Atoi(header.Get("Retry-After"))
				time.Sleep(time.Duration(min(max(wait, 1), 15)) * time.Second)
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		log.Printf("generated a line of %d characters", len([]rune(text)))
		c.save(file, pcm)
		return pcm, nil
	}
}

func (c *client) save(file string, pcm []byte) {
	err := os.MkdirAll(c.cacheDir, 0o700)
	if err == nil {
		if err = os.WriteFile(file+".tmp", pcm, 0o600); err == nil {
			err = os.Rename(file+".tmp", file)
		}
	}
	if err != nil {
		log.Print("could not save the line, playing it again will use credits: ", err)
		return
	}
	entries, _ := os.ReadDir(c.cacheDir)
	var infos []os.FileInfo
	var total int64
	for _, e := range entries {
		if i, err := e.Info(); err == nil && filepath.Ext(e.Name()) == ".pcm" {
			infos, total = append(infos, i), total+i.Size()
		}
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].ModTime().Before(infos[j].ModTime()) })
	for _, i := range infos {
		if total <= cacheLimit {
			break
		}
		if os.Remove(filepath.Join(c.cacheDir, i.Name())) == nil {
			total -= i.Size()
		}
	}
}

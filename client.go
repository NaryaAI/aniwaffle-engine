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
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	version    = "0.1.4"
	userAgent  = "aniwaffle-voicevox/" + version
	clientName = "voicevox/" + version // sent as X-Aniwaffle-Client
	mono       = "waffle:0.1-preview"
	flash      = "waffle:0.1-flash-preview"
	cacheLimit = 500 << 20 // bytes of finished lines kept on disk
)

const (
	errorLimit  = 64 << 10  // bytes read of an error answer
	voicesLimit = 4 << 20   // bytes of the voice list
	audioLimit  = 256 << 20 // bytes of one line, about 46 minutes at 48 kHz
	detailLimit = 300       // characters shown of the API's explanation
)

// expired means that the API no longer has the recording of an order, which may have been charged.
const expired = "idempotency_result_unavailable"

// apiError is a problem to show to the user. status and code come from the API.
type apiError struct {
	status       int
	code, detail string
}

func (e *apiError) Error() string {
	return strings.TrimSuffix(fmt.Sprintf("%d %s: %s", e.status, e.code, e.detail), ": ")
}

type client struct {
	base     string
	key      func() string
	cacheDir string
	http     http.Client
	slots    chan struct{} // the editor exports every line at once; Free allows 3 requests at a time
	mu       sync.Mutex
	jobs     map[string]*job   // line ID to the work on it, only while it runs
	orders   map[string]string // line ID to the Idempotency-Key it is asked for with, until it is saved or expired
}

// job is one line being made. Everyone who asks for the same line meanwhile waits for the same job.
type job struct {
	waiters int // with none left the job is cancelled
	cancel  context.CancelFunc
	done    chan struct{}
	pcm     []byte
	err     error
}

func newClient(base, cacheDir string, key func() string) *client {
	return &client{base: base, key: key, cacheDir: cacheDir,
		http: http.Client{Timeout: 3 * time.Minute, Transport: newTransport(3 * time.Second),
			// The key and the text go to one address only. The redirect comes back as the answer and is refused.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		slots: make(chan struct{}, 2), jobs: map[string]*job{}, orders: map[string]string{}}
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
// Both tries carry the same Idempotency-Key, so the API makes the line once.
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

// usableKey reports whether a key can go into a header. HTTP libraries quote a bad header value in their error.
func usableKey(key string) bool {
	return !strings.ContainsFunc(key, func(r rune) bool { return r <= ' ' || r > '~' })
}

// clean makes text from the server safe to show and log: without the key and control characters, and short.
func clean(text, key string, limit int) string {
	hide := func(s string) string { return strings.ReplaceAll(s, key, "***") }
	text = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if r == unicode.ReplacementChar || unicode.In(r, unicode.C) {
			return -1
		}
		return r
	}, hide(text))
	r := []rune(hide(text))
	if len(r) > limit {
		return string(r[:limit]) + "…"
	}
	return string(r)
}

func refusal(status int, data []byte, key string) *apiError {
	if status < 400 || status > 599 { // a redirect or something that is not from the API
		return &apiError{502, "bad_response", fmt.Sprintf("aniwaffle.com answered with status %d, which the engine does not accept.", status)}
	}
	e := &apiError{status: status, code: "http_" + strconv.Itoa(status)}
	var parsed struct{ Code, Detail string }
	if json.Unmarshal(data, &parsed) == nil {
		if code := clean(parsed.Code, key, 60); code != "" {
			e.code = code
		}
		e.detail = clean(parsed.Detail, key, detailLimit)
	}
	return e
}

// readLimited reads a body to its end, or stops with ok false when it is longer than limit.
func readLimited(r io.Reader, limit int64) (data []byte, ok bool, err error) {
	data, err = io.ReadAll(io.LimitReader(r, limit+1))
	return data, int64(len(data)) <= limit, err
}

func (c *client) do(ctx context.Context, method, path, key, once string, body []byte, limit int64) ([]byte, http.Header, error) {
	if key == "" {
		return nil, nil, &apiError{401, "no_key", "No API key is set."}
	}
	if !usableKey(key) {
		return nil, nil, &apiError{401, "bad_key", "The API key contains a space, a line break or another character that no key has."}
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
	if res.StatusCode != 200 {
		data, _, _ := readLimited(res.Body, errorLimit) // a cut or oversize explanation still leaves the status
		return nil, res.Header, refusal(res.StatusCode, data, key)
	}
	data, ok, err := readLimited(res.Body, limit)
	if err != nil {
		return nil, nil, &apiError{502, "network", "The connection to aniwaffle.com was cut."}
	}
	if !ok {
		return nil, nil, &apiError{502, "bad_response", "The answer from aniwaffle.com is too large."}
	}
	return data, res.Header, nil
}

// voices asks for the voices that can speak, in the order of place.
func (c *client) voices(ctx context.Context, key string) ([]Voice, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	data, _, err := c.do(ctx, "GET", "/v1/voices", key, "", nil, voicesLimit)
	if err != nil {
		return nil, err
	}
	var out struct{ Voices []Voice }
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, &apiError{502, "bad_response", "The voice list could not be read."}
	}
	list := slices.DeleteFunc(out.Voices, func(v Voice) bool { return !v.speaks() })
	slices.SortStableFunc(list, func(a, b Voice) int { return a.place() - b.place() })
	return list, nil
}

// speech returns 16-bit mono PCM. The same line, voice, model and rate is generated once and then read from disk.
// When ctx ends, the caller leaves. The work goes on for others who wait for the same line, otherwise it stops.
func (c *client) speech(ctx context.Context, text, voice, model string, rate int) ([]byte, error) {
	id := fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%q %q %q %d", text, voice, model, rate)))
	for {
		if ctx.Err() != nil { // nobody waits for this line any more, so it must not start
			return nil, ctx.Err()
		}
		c.mu.Lock()
		j := c.jobs[id]
		if j != nil && j.waiters == 0 { // cancelled and still stopping: its request must be on record before a new one
			c.mu.Unlock()
			select {
			case <-j.done:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if j == nil {
			work, cancel := context.WithCancel(context.Background())
			j = &job{cancel: cancel, done: make(chan struct{})}
			c.jobs[id] = j
			go func() {
				j.pcm, j.err = c.make(work, id, text, voice, model, rate)
				cancel()
				c.mu.Lock()
				delete(c.jobs, id)
				c.mu.Unlock()
				close(j.done)
			}()
		}
		j.waiters++
		c.mu.Unlock()

		select {
		case <-j.done:
			if e, ok := j.err.(*apiError); ok && e.code == expired {
				c.forget(id) // only here: the caller is still there and gets the message
			}
			return j.pcm, j.err
		case <-ctx.Done():
			c.mu.Lock()
			if j.waiters--; j.waiters == 0 {
				j.cancel()
			}
			c.mu.Unlock()
			return nil, ctx.Err()
		}
	}
}

// order gives the Idempotency-Key of a line. It stays the same after every failure, because an earlier request
// may have been charged. The next request with it then gets the same recording.
func (c *client) order(id string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.orders[id] == "" {
		c.orders[id] = rand.Text()
	}
	return c.orders[id]
}

// forget makes the next request for a line a new order. The line is saved, or the caller learns that it expired.
func (c *client) forget(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.orders, id)
}

func (c *client) make(ctx context.Context, id, text, voice, model string, rate int) ([]byte, error) {
	file := filepath.Join(c.cacheDir, id+".pcm")
	if pcm, err := os.ReadFile(file); err == nil && len(pcm) > 0 && len(pcm)%2 == 0 {
		now := time.Now()
		os.Chtimes(file, now, now)
		log.Print("played a saved line, no credits used")
		return pcm, nil
	}

	body, _ := json.Marshal(map[string]any{"text": text, "voice_id": voice, "model": model,
		"output_format": fmt.Sprintf("pcm_%d", rate), "realtime": true})
	select {
	case c.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.slots }()
	once := c.order(id)
	for try := 0; ; try++ {
		if ctx.Err() != nil { // the slot and the last listener's leaving can come at the same moment
			return nil, ctx.Err()
		}
		pcm, header, err := c.do(ctx, "POST", "/v1/tts", c.key(), once, body, audioLimit)
		if err == nil {
			err = checkAudio(pcm, header.Get("Content-Type"), rate)
		}
		if err == nil {
			log.Printf("generated a line of %d characters", len([]rune(text)))
			if err := c.save(file, pcm); err != nil {
				log.Print("could not save the line, playing it again asks for the same recording: ", err)
			} else {
				c.forget(id)
			}
			return pcm, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		e := problemOf(err)
		if e.status == 410 { // Only the user can decide to pay for another take.
			return nil, &apiError{410, expired, "The recording is no longer available. It may already have been charged. " +
				"Playing the line again makes a new one and can cost credits."}
		}
		if (e.code != "idempotency_in_progress" && e.status != 429) || try == 5 {
			return nil, err
		}
		wait, _ := strconv.Atoi(header.Get("Retry-After"))
		select {
		case <-time.After(time.Duration(min(max(wait, 1), 15)) * time.Second):
		case <-ctx.Done():
		}
	}
}

// checkAudio refuses an answer that is not the audio that was asked for, before it is saved.
func checkAudio(pcm []byte, contentType string, rate int) error {
	kind, params, err := mime.ParseMediaType(contentType)
	if err != nil || kind != "audio/pcm" || params["rate"] != strconv.Itoa(rate) || params["channels"] != "1" || len(pcm) == 0 || len(pcm)%2 != 0 {
		return &apiError{502, "bad_response", "The answer from aniwaffle.com is not the audio that was asked for."}
	}
	return nil
}

// save keeps a line on disk and makes room for it.
func (c *client) save(file string, pcm []byte) error {
	if err := os.MkdirAll(c.cacheDir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(file+".tmp", pcm, 0o600); err != nil {
		return err
	}
	if err := os.Rename(file+".tmp", file); err != nil {
		return err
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
	return nil
}

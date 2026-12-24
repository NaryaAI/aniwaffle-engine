package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// These tests run on synctest's own clock, which moves only when everything waits. So the times are exact
// and a busy computer changes nothing. The network has to be in memory for that.

// cable is a network cable in front of a server. While it is unplugged, new connections get no answer.
// A connection that was open when it was unplugged stays silent for ever, without an error.
type cable struct {
	incoming  chan net.Conn
	closed    chan struct{}
	unplugged atomic.Bool
	mu        sync.Mutex
	open      []*atomic.Bool
	ends      []net.Conn
}

func newCable() *cable {
	return &cable{incoming: make(chan net.Conn), closed: make(chan struct{})}
}

func (c *cable) Accept() (net.Conn, error) {
	select {
	case conn := <-c.incoming:
		return conn, nil
	case <-c.closed:
		return nil, net.ErrClosed
	}
}

func (c *cable) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443} }

func (c *cable) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case <-c.closed:
	default:
		close(c.closed)
	}
	for _, end := range c.ends {
		end.Close()
	}
	return nil
}

func (c *cable) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	near, a := net.Pipe()
	b, far := net.Pipe()
	dead := &atomic.Bool{}
	c.mu.Lock()
	c.open, c.ends = append(c.open, dead), append(c.ends, near, a, b, far)
	c.mu.Unlock()
	if c.unplugged.Load() {
		return near, nil
	}
	pass := func(to, from net.Conn) {
		buffer := make(chan []byte, 1000) // as in the kernel, so both sides can write at once
		go func() {
			for data := range buffer {
				if !dead.Load() {
					to.Write(data)
				}
			}
			if !dead.Load() {
				to.Close()
			}
		}()
		for {
			data := make([]byte, 32<<10)
			n, err := from.Read(data)
			if err != nil {
				close(buffer)
				return
			}
			buffer <- data[:n]
		}
	}
	go pass(a, b)
	go pass(b, a)
	select {
	case c.incoming <- far:
		return near, nil
	case <-c.closed:
		return nil, net.ErrClosed
	}
}

func (c *cable) unplug() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.unplugged.Store(true)
	for _, dead := range c.open {
		dead.Store(true)
	}
}

// speaker stands for aniwaffle.com. answer gets each speech request; the rest is recorded.
type speaker struct {
	mu     sync.Mutex
	keys   []string // Idempotency-Key of each request
	left   int      // requests whose caller went away
	answer func(n int, w http.ResponseWriter, r *http.Request)
}

func (u *speaker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, r.Body)
	u.mu.Lock()
	u.keys = append(u.keys, r.Header.Get("Idempotency-Key"))
	n, answer := len(u.keys), u.answer
	u.mu.Unlock()
	w.Header().Set("Content-Type", "audio/pcm;rate=48000;channels=1")
	if answer != nil {
		answer(n, w, r)
	} else {
		w.Write(make([]byte, 9600))
	}
	if r.Context().Err() != nil {
		u.mu.Lock()
		u.left++
		u.mu.Unlock()
	}
}

func (u *speaker) set(answer func(int, http.ResponseWriter, *http.Request)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.answer = answer
}

func (u *speaker) sent() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.keys...)
}

// after answers with a line once the time d has passed, unless the caller leaves.
func after(d time.Duration) func(int, http.ResponseWriter, *http.Request) {
	return func(_ int, w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(d):
			w.Write(make([]byte, 9600))
		case <-r.Context().Done():
		}
	}
}

// inBubble connects an engine with a speaker over HTTP/2, as with the real service.
func inBubble(t *testing.T, test func(t *testing.T, s *server, up *speaker, net *cable)) {
	synctest.Test(t, func(t *testing.T) {
		line, up := newCable(), &speaker{}
		web := &httptest.Server{Listener: line, Config: &http.Server{Handler: up}, EnableHTTP2: true}
		web.StartTLS()
		s := start(t, web.URL, t.TempDir(), "good")
		transport := s.api.http.Transport.(*http.Transport)
		transport.DialContext = line.dial
		transport.TLSClientConfig = web.Client().Transport.(*http.Transport).TLSClientConfig
		test(t, s, up, line)
		transport.CloseIdleConnections()
		line.Close()
		web.Config.Close()
	})
}

func TestLostNetwork(t *testing.T) {
	inBubble(t, func(t *testing.T, s *server, up *speaker, line *cable) {
		const patience = 3 * time.Second
		play := func(what, text string, want int, most time.Duration) {
			t.Helper()
			query := ask(s, "POST", "/audio_query?speaker=6800&text="+url.QueryEscape(text), "", own, "").Body.String()
			start := time.Now()
			w := ask(s, "POST", "/synthesis?speaker=6800", query, own, "")
			if took := time.Since(start); w.Code != want || took > most || want == 502 && !strings.Contains(w.Body.String(), "network") {
				t.Errorf("%s: %d after %v, %.200s", what, w.Code, took, w.Body)
			}
		}
		play("a first line", "一", 200, 0)
		up.set(after(2 * time.Minute))
		play("a slow answer must finish", "二", 200, 2*time.Minute)
		if n := len(up.sent()); n != 2 {
			t.Errorf("%d requests for two lines", n)
		}

		time.AfterFunc(time.Second, line.unplug)
		play("unplugged while speaking", "三", 502, time.Second+3*patience)
		cut := up.sent()[2]
		play("still unplugged", "四", 502, patience) // one wait, not another one for the voice list
		if page := ask(s, "GET", "/", "", own, "").Body.String(); !strings.Contains(page, "cannot be reached") {
			t.Error("the page does not give the reason")
		}

		up.set(nil)
		line.unplugged.Store(false)
		play("plugged in again", "四", 200, 0)
		play("the unplugged line again", "三", 200, 0)
		if keys := up.sent(); keys[len(keys)-1] != cut || cut == "" {
			t.Error("the line that got no answer was sent with a new key")
		}

		before := len(up.sent())
		line.unplug() // a short loss between two lines, over before the next one
		line.unplugged.Store(false)
		play("the kept connection is dead", "五", 200, 3*patience)
		if n := len(up.sent()) - before; n != 1 {
			t.Errorf("%d requests for one line", n)
		}
		if len(s.api.jobs)+len(s.api.unsure) != 0 {
			t.Error("finished lines leave something behind")
		}
	})
}

func TestCallersWhoLeave(t *testing.T) {
	speak := func(ctx context.Context, s *server, text string) error {
		pcm, err := s.api.speech(ctx, text, "builtin_voice_068", mono, 48000)
		if err == nil && len(pcm) != 9600 {
			t.Error(len(pcm), "bytes")
		}
		return err
	}
	t.Run("while waiting for a slot", func(t *testing.T) {
		inBubble(t, func(t *testing.T, s *server, up *speaker, _ *cable) {
			up.set(after(time.Minute))
			var all sync.WaitGroup
			for _, text := range []string{"一", "二"} {
				all.Go(func() {
					if err := speak(t.Context(), s, text); err != nil {
						t.Error(err)
					}
				})
			}
			synctest.Wait()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if err := speak(ctx, s, "三"); err != context.DeadlineExceeded {
				t.Error(err)
			}
			all.Wait()
			time.Sleep(time.Hour)
			if n := len(up.sent()); n != 2 {
				t.Errorf("%d requests, but nobody waited for the third line", n)
			}
		})
	})
	t.Run("while the line is made", func(t *testing.T) {
		inBubble(t, func(t *testing.T, s *server, up *speaker, _ *cable) {
			up.set(after(time.Minute))
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if speak(ctx, s, "一") == nil {
				t.Error("did not leave")
			}
			synctest.Wait()
			up.mu.Lock()
			if up.left != 1 {
				t.Error("the request goes on")
			}
			up.mu.Unlock()
			if err := speak(t.Context(), s, "一"); err != nil {
				t.Error(err)
			}
			if keys := up.sent(); len(keys) != 2 || keys[0] != keys[1] {
				t.Error("the next play does not ask for the same result", len(keys))
			}
			if len(s.api.jobs)+len(s.api.unsure) != 0 {
				t.Error("the finished line leaves something behind")
			}
		})
	})
	t.Run("while another one waits for the same line", func(t *testing.T) {
		inBubble(t, func(t *testing.T, s *server, up *speaker, _ *cable) {
			up.set(after(time.Minute))
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			go speak(ctx, s, "一")
			synctest.Wait()
			if err := speak(t.Context(), s, "一"); err != nil || len(up.sent()) != 1 {
				t.Error(err, len(up.sent()))
			}
		})
	})
	t.Run("before a retry", func(t *testing.T) {
		inBubble(t, func(t *testing.T, s *server, up *speaker, _ *cable) {
			up.set(func(_ int, w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "10")
				w.WriteHeader(429)
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if speak(ctx, s, "一") == nil {
				t.Error("did not leave")
			}
			time.Sleep(time.Hour)
			if n := len(up.sent()); n != 1 {
				t.Errorf("%d requests", n)
			}
		})
	})
}

func TestRetries(t *testing.T) {
	refuse := func(status int, code string) func(int, http.ResponseWriter, *http.Request) {
		return func(_ int, w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			io.WriteString(w, `{"code":"`+code+`","detail":"d"}`)
		}
	}
	inBubble(t, func(t *testing.T, s *server, up *speaker, _ *cable) {
		speak := func() error {
			_, err := s.api.speech(t.Context(), "一", "builtin_voice_068", mono, 48000)
			return err
		}
		up.set(refuse(409, "idempotency_in_progress"))
		if err := speak(); err == nil || !strings.HasPrefix(err.Error(), "409 ") {
			t.Error(err)
		}
		up.set(refuse(503, "unavailable")) // not repeated by itself
		if err := speak(); err == nil || !strings.HasPrefix(err.Error(), "503 ") {
			t.Error(err)
		}
		keys := up.sent()
		for _, key := range keys {
			if key != keys[0] {
				t.Error("a line that may exist was asked for with a new key")
			}
		}
		if len(keys) != 7 {
			t.Errorf("%d requests", len(keys))
		}
		up.set(func(n int, w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Idempotency-Key") == keys[0] {
				refuse(410, "idempotency_result_unavailable")(n, w, r)
				return
			}
			w.Write(make([]byte, 9600))
		})
		if err := speak(); err != nil || len(up.sent()) != 9 {
			t.Error(err, len(up.sent()))
		}
		up.set(refuse(429, "rate_limited"))
		_, err := s.api.speech(t.Context(), "二", "builtin_voice_068", mono, 48000)
		if err == nil || !strings.HasPrefix(err.Error(), "429 rate_limited") || len(s.api.unsure) != 0 {
			t.Error(err, len(s.api.unsure))
		}
	})
}

// The server's timeouts end a caller who sends nothing, but not a line that takes long.
func TestServerTimeouts(t *testing.T) {
	inBubble(t, func(t *testing.T, s *server, up *speaker, _ *cable) {
		up.set(after(150 * time.Second))
		local := newCable()
		go s.serve(local)
		browser := &http.Client{Transport: &http.Transport{DialContext: local.dial}}
		query := ask(s, "POST", "/audio_query?speaker=6800&text=a", "", own, "").Body.Bytes()
		res, err := browser.Post("http://"+own+"/synthesis?speaker=6800", "application/json", bytes.NewReader(query))
		if err != nil {
			t.Fatal(err)
		}
		if b, err := io.ReadAll(res.Body); res.StatusCode != 200 || err != nil || string(b[:4]) != "RIFF" {
			t.Error("a slow line was cut", res.StatusCode, err)
		}
		res.Body.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		other := bytes.Replace(query, []byte(`"text":"a"`), []byte(`"text":"b"`), 1)
		req, _ := http.NewRequestWithContext(ctx, "POST", "http://"+own+"/synthesis?speaker=6800", bytes.NewReader(other))
		if _, err := browser.Do(req); err == nil {
			t.Error("did not leave")
		}
		synctest.Wait()
		up.mu.Lock()
		if up.left != 1 || len(up.keys) != 2 {
			t.Error("a line goes on after its caller has gone", up.left, len(up.keys))
		}
		up.mu.Unlock()
		if page := ask(s, "GET", "/", "", own, "").Body.String(); strings.Contains(page, "alert") {
			t.Error("leaving is not a problem to report")
		}
		browser.CloseIdleConnections()

		for what, c := range map[string]struct {
			sent string
			most time.Duration
		}{
			"half a header": {"POST /synthesis HTTP/1.1\r\nHost:", 10 * time.Second},
			"half a body":   {"POST /synthesis?speaker=6800 HTTP/1.1\r\nHost: " + own + "\r\nContent-Length: 100\r\n\r\n{", bodyTime + time.Second},
			"idle":          {"GET /version HTTP/1.1\r\nHost: " + own + "\r\n\r\n", 2 * time.Minute},
		} {
			conn, err := local.dial(t.Context(), "", "")
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			io.WriteString(conn, c.sent)
			io.Copy(io.Discard, conn) // until the engine closes it
			if took := time.Since(start); took > c.most {
				t.Errorf("%s: closed after %v", what, took)
			}
		}
		local.Close()
	})
}

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBrowserCommand(t *testing.T) {
	const page = "http://127.0.0.1:50062"
	for system, want := range map[string][]string{
		"darwin":  {"open", page},
		"windows": {"rundll32", "url.dll,FileProtocolHandler", page},
	} {
		if name, args := browserCommand(system, page); !slices.Equal(append([]string{name}, args...), want) {
			t.Error(system, name, args)
		}
	}
	if name, args := browserCommand("linux", page); name != "sh" || len(args) != 4 || args[3] != page || strings.Contains(args[1], page) {
		t.Error(name, args)
	}
}

// ask calls the engine without a network. host and origin are what a browser would send.
func ask(s *server, method, target, body, host, origin string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Host = host
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if strings.HasPrefix(body, "key=") || strings.HasPrefix(body, "model=") {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	w := httptest.NewRecorder()
	s.handler().ServeHTTP(w, r)
	return w
}

const own = "127.0.0.1:50062"

func TestWhoMayCall(t *testing.T) {
	s, _, up := setup(t, "")
	s.origins = []string{"https://permitted.example"}
	if err := s.change(func(c *config) { c.Key = "good" }); err != nil {
		t.Fatal(err)
	}
	up.calls.Store(1) // the test service refuses its first line
	query := ask(s, "POST", "/audio_query?speaker=6800&text=a", "", own, "").Body.String()
	speaking := [][3]string{{"POST", "/audio_query?speaker=6800&text=a", ""}, {"POST", "/synthesis?speaker=6800", query}, {"GET", "/speakers", ""}, {"GET", "/user_dict", ""}}
	changing := [][3]string{{"POST", "/", "model=" + flash}, {"POST", "/user_dict_word?surface=a&pronunciation=b", ""}, {"PUT", "/user_dict_word/x?surface=a&pronunciation=b", ""},
		{"DELETE", "/user_dict_word/x", ""}, {"POST", "/import_user_dict?override=true", "{}"}}
	for origin, may := range map[string][2]bool{ // speaking, changing
		"": {true, true}, "app://.": {true, true}, "http://" + own: {true, true}, "https://permitted.example": {true, true},
		"http://localhost:3000": {true, false}, "http://127.0.0.1:3000": {true, false}, "chrome-extension://abc": {true, false},
		"https://evil.example": {}, "http://localhost.evil.example": {}, "null": {},
	} {
		for i, group := range [][][3]string{speaking, changing} {
			for _, c := range group {
				if w := ask(s, c[0], c[1], c[2], own, origin); (w.Code < 300) != may[i] || !may[i] && w.Code != 403 {
					t.Errorf("origin %q, %s %s: %d %s", origin, c[0], c[1], w.Code, w.Body)
				}
			}
		}
	}
	ask(s, "POST", "/", "key=good&model="+mono, own, "http://localhost:3000")
	if s.model() != flash {
		t.Error("a refused form changed the settings")
	}
}

func TestHostNames(t *testing.T) {
	s, _, _ := setup(t, "")
	for _, c := range []struct {
		given, sent string
		want        bool
	}{
		{"127.0.0.1", own, true}, {"127.0.0.1", "localhost:50062", true}, {"127.0.0.1", "[::1]:50062", true}, {"127.0.0.1", "LOCALHOST.", true},
		{"127.0.0.1", "evil.example:50062", false}, {"127.0.0.1", "192.168.1.5:50062", false}, {"127.0.0.1", "", false}, {"127.0.0.1", "127.0.0.1.evil.example", false},
		{"192.168.1.5", "192.168.1.5:50062", true}, {"192.168.1.5", own, true}, {"192.168.1.5", "192.168.1.6:50062", false},
		{"Studio.local", "studio.local:50062", true},
		{"0.0.0.0", "192.168.1.5:50062", true}, {"::", "[fe80::1]:50062", true}, {"0.0.0.0", "evil.example", false},
	} {
		s.host = c.given
		if w := ask(s, "GET", "/version", "", c.sent, ""); (w.Code == 200) != c.want {
			t.Errorf("--host %s, Host %q: %d", c.given, c.sent, w.Code)
		}
		// A page that points its own name at this computer looks like the engine's own page.
		if w := ask(s, "POST", "/", "model="+mono, c.sent, "http://"+c.sent); (w.Code == 200) != c.want {
			t.Errorf("--host %s, Host %q, settings: %d", c.given, c.sent, w.Code)
		}
	}
}

func TestSettingsFile(t *testing.T) {
	_, _, up := setup(t, "")
	dir := t.TempDir()
	a, b := start(t, up.URL, dir, ""), start(t, up.URL, dir, "")
	if err := a.change(func(c *config) { c.Key = "good"; c.Words["1"] = Word{Surface: "a", Pronunciation: "b"} }); err != nil {
		t.Fatal(err)
	}
	if err := b.change(func(c *config) { c.Model = flash }); err != nil { // started before a saved
		t.Fatal(err)
	}
	c := start(t, up.URL, dir, "")
	if c.key() != "good" || c.model() != flash || len(c.words()) != 1 {
		t.Error("the second change undid the first one")
	}

	file := filepath.Join(dir, "config.json")
	good, _ := os.ReadFile(file)
	for name, spoil := range map[string]func(){
		"damaged":    func() { os.WriteFile(file, []byte(`{"api_key":`), 0o600) },
		"unreadable": func() { os.Remove(file); os.Mkdir(file, 0o700) },
	} {
		spoil()
		if _, err := newServer(up.URL, dir, t.TempDir(), ""); err == nil || !strings.Contains(err.Error(), "settings file") {
			t.Errorf("%s: started with %v", name, err)
		}
		if w := ask(c, "POST", "/", "model="+mono, own, ""); !strings.Contains(w.Body.String(), "could not be saved") || c.model() != flash {
			t.Errorf("%s: a change that was not saved is in use", name)
		}
		if w := ask(c, "DELETE", "/user_dict_word/1", "", own, ""); w.Code != 500 || len(c.words()) != 1 {
			t.Errorf("%s: %d", name, w.Code)
		}
		os.RemoveAll(file)
		os.WriteFile(file, good, 0o600)
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Error("temporary files were left behind", left)
	}
	os.Remove(file)
	if s := start(t, up.URL, dir, ""); s.key() != "" || s.words() == nil {
		t.Error("a missing file means no settings")
	}
}

// Nobody may be held up by a caller who does not read the answer, or by a slow voice list.
func TestStalledCallers(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	defer close(release)
	s := start(t, up.URL, t.TempDir(), "good")
	s.cfg.Words = map[string]Word{"1": {Surface: "b", Pronunciation: strings.Repeat("b", 64<<20)}} // more than the sockets hold
	local := httptest.NewServer(s.handler())
	defer local.Close()
	defer local.CloseClientConnections()

	for _, path := range []string{"/user_dict", "/speakers"} {
		conn, err := net.Dial("tcp", local.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", path, own)
		if path == "/user_dict" {
			conn.Read(make([]byte, 1)) // the reply has begun
		}
	}
	done := make(chan int)
	go func() {
		ask(s, "GET", "/", "", own, "")
		done <- ask(s, "POST", "/audio_query?speaker=6800&text=a", "", own, "").Code
	}()
	select {
	case code := <-done:
		if code != 200 {
			t.Error(code)
		}
	case <-time.After(time.Minute):
		t.Fatal("one stalled caller blocks the others")
	}
}

func TestVoicesOfOtherSuppliers(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"voices":[
			{"id":"other","name":"No 48 kHz","output_formats":["pcm_16000","pcm_24000","pcm_44100"]},
			{"id":"none","name":"Nothing","output_formats":[]},
			{"id":"mine","name":"Mine","capabilities":["tts","voice_tags"],"output_formats":["pcm_24000","aac_44100_128","pcm_48000"]},
			{"id":"builtin_voice_070","name":"Chinatsu","capabilities":["tts"]},
			{"id":"builtin_voice_068","name":"Kohana","output_formats":["pcm_48000","pcm_24000"]}]}`))
	}))
	defer up.Close()
	s := start(t, up.URL, t.TempDir(), "good")
	var names []string
	for _, v := range s.list(t.Context(), true) {
		names = append(names, v.Name)
	}
	if !slices.Equal(names, []string{"Kohana", "Chinatsu", "Mine"}) {
		t.Error(names)
	}
	if _, _, ok := s.style(t.Context(), Voice{ID: "other"}.styleBase()); ok {
		t.Error("a voice that cannot speak can still be chosen by its number")
	}
}

func TestDictionaryOrder(t *testing.T) {
	words := map[string]Word{
		"b": {Surface: "東京", Pronunciation: "とうきょう", Priority: 5},
		"a": {Surface: "東京", Pronunciation: "ひがしきょう", Priority: 4},
		"d": {Surface: "東京都", Pronunciation: "とうきょうと", Priority: 0},
		"f": {Surface: "NASA", Pronunciation: "second", Priority: 5},
		"e": {Surface: "ＮＡＳＡ", Pronunciation: "ナサ", Priority: 5},
	}
	for range 20 { // the order of a map changes
		got, ok := applyDictionary("東京都と東京と[NASA]<happy>", words)
		if want := "とうきょうとととうきょうと[ナサ]<happy>"; got != want || !ok {
			t.Fatal(got, ok)
		}
	}
}

func TestLimits(t *testing.T) {
	s, _, up := setup(t, "good")
	if w := ask(s, "POST", "/synthesis?speaker=6800", strings.Repeat(" ", bodyLimit+1), own, ""); w.Code != 413 {
		t.Error("a request of more than 4 MiB:", w.Code)
	}
	s.cfg.Words = map[string]Word{"1": {Surface: "ａ", Pronunciation: strings.Repeat("あ", 1000)}}
	for n, want := range map[int]int{20: 200, 21: 422} {
		w := ask(s, "POST", "/audio_query?speaker=6800&text="+strings.Repeat("a", n), "", own, "")
		if w.Code != want || want == 422 && !strings.Contains(w.Body.String(), "Split the line") {
			t.Errorf("%d000 characters: %d %.200s", n, w.Code, w.Body)
		}
	}
	// The style and the escapes come on top.
	query, _ := json.Marshal(AudioQuery{AccentPhrases: phrases(strings.Repeat("あ", textLimit-14))})
	if w := ask(s, "POST", "/synthesis?speaker=6801", string(query), own, ""); w.Code != 422 || up.calls.Load() != 0 {
		t.Error("a line that is too long with its style:", w.Code, up.calls.Load())
	}
	if n := characters("a😀あ"); n != 4 {
		t.Error("the API counts an emoji as two:", n)
	}
	if _, ok, _ := readLimited(bytes.NewReader(make([]byte, 11)), 10); ok {
		t.Error("read too much")
	}
	if b, ok, _ := readLimited(bytes.NewReader(make([]byte, 10)), 10); !ok || len(b) != 10 {
		t.Error("the limit itself is allowed")
	}
}

func TestAnswersOfTheAPI(t *testing.T) {
	const key = "awp_secret"
	var answer http.HandlerFunc
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("a redirect was followed") }))
	defer elsewhere.Close()
	calls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; answer(w, r) }))
	defer up.Close()
	problem := func(status int, detail string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(map[string]string{"code": "some_code", "detail": detail})
		}
	}
	audio := func(kind string, size int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", kind)
			w.Write(make([]byte, size))
		}
	}
	const pcm = "audio/pcm;rate=48000;channels=1"
	for name, c := range map[string]struct {
		answer http.HandlerFunc
		status int
		want   string
	}{
		"redirect":       {http.RedirectHandler(elsewhere.URL, 307).ServeHTTP, 502, "502 bad_response: aniwaffle.com answered with status 307"},
		"no detail":      {problem(402, ""), 402, `"402 some_code"`},
		"key and escape": {problem(400, "a\x1b[31m\u202e\nawp_\x00secret "+key+"!"), 400, `"400 some_code: a[31m *** ***!"`},
		"long":           {problem(400, strings.Repeat("あ", 400)), 400, "400 some_code: " + strings.Repeat("あ", 300) + "…\""},
		"huge":           {problem(500, strings.Repeat("x", errorLimit)), 500, `"500 http_500"`},
		"not JSON":       {func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403); fmt.Fprint(w, "<html>") }, 403, `"403 http_403"`},
		"empty":          {audio(pcm, 0), 502, "not the audio"},
		"half a sample":  {audio(pcm, 9601), 502, "not the audio"},
		"a page":         {audio("text/html", 9600), 502, "not the audio"},
		"AAC":            {audio("audio/aac;rate=48000;channels=1", 9600), 502, "not the audio"},
		"WAV":            {audio("audio/wav", 9600), 502, "not the audio"},
		"no rate":        {audio("audio/pcm;channels=1", 9600), 502, "not the audio"},
		"no channels":    {audio("audio/pcm;rate=48000", 9600), 502, "not the audio"},
		"broken type":    {audio(pcm+";x", 9600), 502, "not the audio"},
		"another rate":   {audio("audio/pcm;rate=24000;channels=1", 9600), 502, "not the audio"},
		"stereo":         {audio("audio/pcm;rate=48000;channels=2", 9600), 502, "not the audio"},
		"good":           {audio(pcm, 9600), 200, "RIFF"},
	} {
		answer = c.answer
		s := start(t, up.URL, t.TempDir(), key)
		query := ask(s, "POST", "/audio_query?speaker=6800&text="+url.QueryEscape("あ"), "", own, "").Body.String()
		w := ask(s, "POST", "/synthesis?speaker=6800", query, own, "")
		page := ask(s, "GET", "/", "", own, "").Body.String()
		if w.Code != c.status || !strings.Contains(w.Body.String(), c.want) || strings.Contains(w.Body.String()+page, key) {
			t.Errorf("%s: %d %.400s", name, w.Code, w.Body)
		}
		if saved, _ := os.ReadDir(s.api.cacheDir); (len(saved) == 1) != (c.status == 200) {
			t.Errorf("%s: %d files in the cache", name, len(saved))
		}
		if c.status != 200 && !strings.Contains(page, fmt.Sprint("<small>", c.status, " ")) {
			t.Errorf("%s: the page does not show the status", name)
		}
	}

	answer = func(w http.ResponseWriter, r *http.Request) { w.Write(bytes.Repeat([]byte(" "), voicesLimit+1)) }
	if _, err := start(t, up.URL, t.TempDir(), key).api.voices(t.Context(), key); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Error("a voice list of more than 4 MiB:", err)
	}
}

func TestUnusableKeys(t *testing.T) {
	calls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ }))
	defer up.Close()
	for _, key := range []string{"awp_a b", "awp_a\nb", "awp_a\x00", "awp_あ", "awp_\u00a0b", " ", "\n", " awp_a", "awp_a\n"} {
		dir := t.TempDir()
		stored, _ := json.Marshal(config{Key: key})
		os.WriteFile(filepath.Join(dir, "config.json"), stored, 0o600)
		for from, s := range map[string]*server{"environment": start(t, up.URL, t.TempDir(), key), "file": start(t, up.URL, dir, "")} {
			_, err := s.api.speech(t.Context(), "あ", "builtin_voice_068", mono, 48000)
			if err == nil || !strings.HasPrefix(err.Error(), "401 bad_key: ") || strings.Contains(err.Error(), "awp_") {
				t.Errorf("%q from the %s: %v", key, from, err)
			}
		}
		s := start(t, up.URL, t.TempDir(), "")
		if w := ask(s, "POST", "/", "key="+url.QueryEscape(key)+"&model="+mono, own, ""); !strings.Contains(w.Body.String(), "wrong or disabled") || s.key() != "" {
			t.Errorf("%q from the page was accepted", key)
		}
	}
	if calls != 0 {
		t.Error(calls, "requests with an unusable key")
	}
}

// Pasting a key does not help while the environment has one, and the page then has no field for it.
func TestWrongKeyInTheEnvironment(t *testing.T) {
	for from, s := range map[string]*server{"environment": first(setup(t, "bad")), "page": first(setup(t, ""))} {
		if from == "page" {
			s.change(func(c *config) { c.Key = "bad" })
		}
		query := ask(s, "POST", "/audio_query?speaker=6800&text=a", "", own, "").Body.String()
		ask(s, "POST", "/synthesis?speaker=6800", query, own, "")
		for path, want := range map[string]string{"/": "Correct it there", "/?ja": "環境変数を直して"} {
			page := ask(s, "GET", path, "", own, "").Body.String()
			if !strings.Contains(page, "401 unauthorized") || strings.Contains(page, want) != (from == "environment") || strings.Contains(page, `type="password"`) != (from == "page") {
				t.Errorf("key from the %s: %s", from, page)
			}
		}
	}
}

func first(s *server, _ *httptest.Server, _ *upstream) *server { return s }

// The user has to find the page, whatever port the engine got.
func TestAnotherPort(t *testing.T) {
	const other = "127.0.0.1:50063"
	for _, c := range []struct {
		key    string
		moved  bool
		opened int
	}{{"good", false, 0}, {"good", true, 1}, {"", false, 1}, {"", true, 1}} {
		s, _, _ := setup(t, c.key)
		opened := 0
		s.moved, s.browse = c.moved, func() { opened++ }
		s.welcome()
		page := ask(s, "GET", "/", "", other, "").Body.String()
		if opened != c.opened || strings.Contains(page, "now at <code>http://"+other+"</code>") != c.moved || strings.Contains(page, "Paste your") != (c.key == "") {
			t.Errorf("%+v: opened %d, %s", c, opened, page)
		}
		if help := ask(s, "GET", "/engine_manifest", "", other, "").Body.String(); !strings.Contains(help, "(http://"+other+")") {
			t.Error("the editor's help does not have the address in use")
		}
	}
}

func TestSettingsForm(t *testing.T) {
	s, _, _ := setup(t, "")
	if w := ask(s, "POST", "/", "key=good&model="+flash, own, ""); !strings.Contains(w.Body.String(), "Saved.") {
		t.Fatal(w.Body)
	}
	before, _ := os.ReadFile(s.file)
	for name, form := range map[string]string{
		"too large":     "model=" + mono + "&x=" + strings.Repeat("a", bodyLimit),
		"broken":        "model=" + mono + "&x=%zz",
		"unknown model": "model=other",
		"no model":      "key=good",
	} {
		w := ask(s, "POST", "/", form, own, "")
		after, _ := os.ReadFile(s.file)
		if !strings.Contains(w.Body.String(), "could not be saved") || s.model() != flash || s.key() != "good" || !bytes.Equal(before, after) {
			t.Errorf("%s: the settings changed or the page does not say why not", name)
		}
	}
	if ask(s, "POST", "/", "key=&model="+mono, own, ""); s.key() != "good" || s.model() != mono {
		t.Error("an empty key field keeps the key")
	}
}

// The names of another workspace's voices must not stay on after the key was changed.
func TestNewKeyBringsItsVoices(t *testing.T) {
	calls, stalled := map[string]int{}, make(chan struct{})
	entered := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if key == "a" {
			close(entered)
			<-stalled
		} else {
			calls[key]++
		}
		if calls[key] > 1 {
			w.WriteHeader(500)
			return
		}
		fmt.Fprintf(w, `{"voices":[{"id":"x_%s","name":"of %s"},{"id":"builtin_voice_068","name":"Kohana"}]}`, key, key)
	}))
	defer up.Close()
	s := start(t, up.URL, t.TempDir(), "")
	s.change(func(c *config) { c.Key = "a" })
	late := make(chan struct{})
	go func() { s.list(t.Context(), true); close(late) }() // still on its way when the key changes
	<-entered
	if w := ask(s, "POST", "/", "key=b&model="+mono, own, ""); !strings.Contains(w.Body.String(), "Saved.") {
		t.Fatal(w.Body)
	}
	close(stalled)
	<-late
	if v := s.list(t.Context(), false); len(v) != 2 || v[0].Name != "Kohana" || v[1].Name != "of b" || calls["b"] != 1 {
		t.Error(v, calls)
	}
}

func TestLastProblemStays(t *testing.T) {
	fails := true
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fails {
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Content-Type", "audio/pcm;rate=48000;channels=1")
		w.Write(make([]byte, 9600))
	}))
	defer up.Close()
	s := start(t, up.URL, t.TempDir(), "good")
	play := func(text string) int {
		query := ask(s, "POST", "/audio_query?speaker=6800&text="+text, "", own, "").Body.String()
		return ask(s, "POST", "/synthesis?speaker=6800", query, own, "").Code
	}
	shown := func() bool { return strings.Contains(ask(s, "GET", "/", "", own, "").Body.String(), "403 http_403") }
	if play("a") != 403 || !shown() {
		t.Fatal("the problem is not on the page")
	}
	fails = false
	if play("b") != 200 || !shown() {
		t.Error("another line took the reason away")
	}
	if play("a") != 200 || shown() {
		t.Error("the line plays, but the page still shows its problem")
	}
	fails = true
	if play("c"); !shown() {
		t.Error("no problem")
	}
	if ask(s, "POST", "/", "model="+mono, own, ""); shown() {
		t.Error("changed settings start afresh")
	}
}

// The path holds the name of the computer's user. It belongs in the local log only.
func TestPathsStayInTheLog(t *testing.T) {
	s, _, _ := setup(t, "good")
	os.Mkdir(s.file, 0o700)
	for _, w := range []*httptest.ResponseRecorder{
		ask(s, "POST", "/", "model="+mono, own, ""), ask(s, "GET", "/", "", own, ""), ask(s, "DELETE", "/user_dict_word/1", "", own, ""),
		ask(s, "POST", "/user_dict_word?surface=a&pronunciation=b", "", own, ""),
	} {
		if strings.Contains(w.Body.String(), filepath.Dir(s.file)) || strings.Contains(w.Body.String(), "config.json") {
			t.Errorf("%.500s", w.Body)
		}
	}
}

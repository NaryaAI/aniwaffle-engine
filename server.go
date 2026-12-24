package main

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"crypto/rand"
	"fmt"
)

//go:embed engine_manifest.json
var manifestJSON []byte

//go:embed page.html
var pageHTML string

//go:embed licenses/GO_LICENSE
var goLicense string

const (
	defaultRate = 48000
	bodyLimit   = 4 << 20 // bytes of one local request, a dictionary import is the largest
	bodyTime    = time.Minute
)

type Word struct {
	Surface               string `json:"surface"`
	Priority              int    `json:"priority"`
	ContextID             int    `json:"context_id"`
	PartOfSpeech          string `json:"part_of_speech"`
	PartOfSpeechDetail1   string `json:"part_of_speech_detail_1"`
	PartOfSpeechDetail2   string `json:"part_of_speech_detail_2"`
	PartOfSpeechDetail3   string `json:"part_of_speech_detail_3"`
	InflectionalType      string `json:"inflectional_type"`
	InflectionalForm      string `json:"inflectional_form"`
	Stem                  string `json:"stem"`
	Yomi                  string `json:"yomi"`
	Pronunciation         string `json:"pronunciation"`
	AccentType            int    `json:"accent_type"`
	MoraCount             *int   `json:"mora_count"`
	AccentAssociativeRule string `json:"accent_associative_rule"`
}

type config struct {
	Key   string          `json:"api_key,omitempty"`
	Model string          `json:"model,omitempty"`
	Words map[string]Word `json:"dictionary,omitempty"`
}

// problem stays on the settings page until the same line plays or the settings change.
type problem struct {
	*apiError
	line string    // the voice and text it is about, or empty
	at   time.Time // so that the user can tell an old one
}

type server struct {
	api        *client
	host       string   // the address given with --host
	moved      bool     // the editor gave the engine another port, because the usual one is in use
	origins    []string // the web origins given with --allow-origin
	browse     func()   // opens the settings page, or nil
	onSpeakers func()   // called when a client loads the voices, or nil
	file       string
	envKey     string
	trace      bool

	saving sync.Mutex // one change of the settings file at a time

	mu       sync.Mutex      // never held while a reply is written or a file or the network is used
	cfg      config          // replaced as a whole, so its dictionary can be read without the lock
	problem  problem         // what went wrong last, for the settings page
	expired  map[string]bool // lines whose recording is gone, until they play or the settings change
	browseAt time.Time

	voiceMu  sync.Mutex
	voices   []Voice // replaced as a whole
	voicesAt time.Time
	fetch    *voiceFetch // running request for the list, or nil
}

func newServer(base, configDir, cacheDir, envKey string) (*server, error) {
	s := &server{host: "127.0.0.1", file: filepath.Join(configDir, "config.json"), envKey: envKey, voices: builtIn, expired: map[string]bool{}}
	var err error
	if s.cfg, err = s.load(); err != nil {
		return nil, err
	}
	s.api = newClient(base, cacheDir, s.key)
	return s, nil
}

// load reads the settings file. Only a missing file means that there are no settings yet: taking an
// unreadable one for empty would erase the key and the dictionary at the next change.
func (s *server) load() (config, error) {
	var c config
	b, err := os.ReadFile(s.file)
	if err == nil {
		if json.Unmarshal(b, &c) != nil {
			return c, fmt.Errorf("the settings file %s is damaged. Correct it, or delete it and set the key again", s.file)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return c, fmt.Errorf("the settings file cannot be read: %w", err)
	}
	if c.Words == nil {
		c.Words = map[string]Word{}
	}
	return c, nil
}

func (s *server) key() string {
	if s.envKey != "" {
		return s.envKey
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Key
}

func (s *server) model() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.Model == flash {
		return flash
	}
	return mono
}

// change edits what the file holds now, saves it with access for this user only, and then uses it.
// If anything fails, the running settings stay as they are.
func (s *server) change(edit func(*config)) error {
	s.saving.Lock()
	defer s.saving.Unlock()
	c, err := s.load()
	if err != nil {
		return err
	}
	edit(&c)
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.file)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "config-*.tmp") // mode 0600
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err == nil {
		err = os.Rename(f.Name(), s.file)
	}
	if err != nil {
		os.Remove(f.Name())
		return err
	}
	s.mu.Lock()
	s.cfg = c
	s.mu.Unlock()
	return nil
}

// words returns the dictionary. It is never changed in place.
func (s *server) words() map[string]Word {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Words
}

func problemOf(err error) *apiError {
	e := &apiError{500, "internal", "Something went wrong. The engine's log says more."}
	errors.As(err, &e)
	return e
}

func (s *server) setProblem(e *apiError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.problem = problem{e, "", time.Now()}
	clear(s.expired)
}

// played forgets the last problem if it was about this line.
func (s *server) played(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.expired, line)
	if s.problem.line == line {
		s.problem = problem{}
	}
}

// welcome opens the settings page at the start if the user has to know something: that the key is missing,
// or that the engine has another address than usual.
func (s *server) welcome() {
	if s.key() == "" {
		s.report(&apiError{401, "no_key", "No API key is set."}, "")
	} else if s.moved {
		s.browse()
	}
}

// report remembers a problem for the settings page and opens that page.
// The editor itself only says that playback failed, never why.
func (s *server) report(err error, line string) *apiError {
	log.Print("problem: ", err)
	e := problemOf(err)
	s.mu.Lock()
	open := time.Since(s.browseAt) > 30*time.Second
	if e.code == expired { // Playing this line again can cost credits twice, so no other problem may hide it.
		open = open || len(s.expired) == 0
		s.expired[line] = true
		if s.problem.line == line {
			s.problem = problem{} // an earlier failure of the same line
		}
	} else {
		s.problem = problem{e, line, time.Now()}
	}
	open = open && s.browse != nil
	if open {
		s.browseAt = time.Now()
	}
	s.mu.Unlock()
	if open {
		s.browse()
	}
	return e
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"detail": detail})
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	b, err := io.ReadAll(r.Body)
	if large := (*http.MaxBytesError)(nil); errors.As(err, &large) {
		fail(w, 413, "The request body is larger than 4 MiB.")
		return false
	}
	if err != nil || json.Unmarshal(b, v) != nil {
		fail(w, 422, "The request body is not valid JSON for this address.")
		return false
	}
	return true
}

func isLoopback(host string) bool {
	return host == "localhost" || strings.HasSuffix(host, ".localhost") || net.ParseIP(host).IsLoopback()
}

// ownHost reports whether a request was sent to an address of this engine. A web page can point a name of
// its own at 127.0.0.1, and the browser then takes the engine for a part of that page.
func (s *server) ownHost(address string) bool {
	host := address
	if h, _, err := net.SplitHostPort(address); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if ip := net.ParseIP(s.host); ip != nil && ip.IsUnspecified() && net.ParseIP(host) != nil {
		return true // --host 0.0.0.0 stands for every address of this computer, but for no name
	}
	return isLoopback(host) || host != "" && host == strings.ToLower(s.host)
}

// trusted are the origins that may also change the settings and the dictionary: programs, which send no
// origin, the editor, the engine's own page and what the user permitted.
func (s *server) trusted(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	return origin == "" || origin == "app://." || origin == "http://"+r.Host || slices.Contains(s.origins, origin)
}

// allowed keeps web pages from spending the user's credits: only local apps may call from a browser.
func (s *server) allowed(r *http.Request) bool {
	u, err := url.Parse(r.Header.Get("Origin"))
	return s.trusted(r) || (err == nil && (isLoopback(u.Hostname()) || strings.HasSuffix(u.Scheme, "-extension")))
}

// onlyTrusted guards a route that changes the settings or the dictionary.
func (s *server) onlyTrusted(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.trusted(r) {
			fail(w, 403, "This web page may not change the engine's settings or dictionary. Start it with --allow-origin to permit one.")
			return
		}
		h(w, r)
	}
}

// serve has no write timeout, because a long line can take minutes. The read timeout ends with the request body.
func (s *server) serve(l net.Listener) error {
	return (&http.Server{Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: bodyTime, IdleTimeout: 2 * time.Minute}).Serve(l)
}

func (s *server) handler() http.Handler {
	m := http.NewServeMux()
	ok := func(path string, v any) {
		m.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) { reply(w, v) })
	}
	ok("GET /version", version)
	ok("GET /core_versions", []string{version})
	m.HandleFunc("GET /engine_manifest", func(w http.ResponseWriter, r *http.Request) { reply(w, manifest("http://"+r.Host)) })
	ok("GET /supported_devices", map[string]bool{"cpu": true, "cuda": false, "dml": false})
	ok("GET /is_initialized_speaker", true) // nothing to load
	m.HandleFunc("POST /initialize_speaker", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })

	m.HandleFunc("GET /speakers", s.speakers)
	m.HandleFunc("GET /speaker_info", s.speakerInfo)
	m.HandleFunc("GET /voice.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(orb(r.FormValue("id"), 256))
	})

	m.HandleFunc("POST /audio_query", func(w http.ResponseWriter, r *http.Request) {
		if p, ok := s.phrases(w, r); ok {
			reply(w, AudioQuery{AccentPhrases: p, SpeedScale: 1, IntonationScale: 1, VolumeScale: 1,
				PrePhonemeLength: 0.1, PostPhonemeLength: 0.1, PauseLengthScale: 1,
				OutputSamplingRate: defaultRate, Kana: AudioQuery{AccentPhrases: p}.text()})
		}
	})
	m.HandleFunc("POST /accent_phrases", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("is_kana") == "true" {
			// The editor then asks again with the plain text, which keeps the reading as the user typed it.
			fail(w, 400, "Accent notation is not supported. Send plain text.")
			return
		}
		if p, ok := s.phrases(w, r); ok {
			reply(w, p)
		}
	})
	// Asked after an accent or phrase edit. Pitch and length do not apply, so nothing changes.
	for _, path := range []string{"POST /mora_data", "POST /mora_length", "POST /mora_pitch"} {
		m.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			var p []Phrase
			if readJSON(w, r, &p) {
				reply(w, p)
			}
		})
	}
	m.HandleFunc("POST /synthesis", s.synthesis)

	m.HandleFunc("GET /user_dict", func(w http.ResponseWriter, r *http.Request) {
		reply(w, s.words())
	})
	m.HandleFunc("POST /user_dict_word", s.onlyTrusted(s.putWord))
	m.HandleFunc("PUT /user_dict_word/{id}", s.onlyTrusted(s.putWord))
	m.HandleFunc("DELETE /user_dict_word/{id}", s.onlyTrusted(func(w http.ResponseWriter, r *http.Request) {
		s.saved(w, s.change(func(c *config) { delete(c.Words, r.PathValue("id")) }))
	}))
	m.HandleFunc("POST /import_user_dict", s.onlyTrusted(func(w http.ResponseWriter, r *http.Request) {
		var words map[string]Word
		if !readJSON(w, r, &words) {
			return
		}
		s.saved(w, s.change(func(c *config) {
			for id, word := range words {
				if _, exists := c.Words[id]; !exists || r.FormValue("override") == "true" {
					c.Words[id] = word
				}
			}
		}))
	}))

	m.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { s.page(w, r, "") })
	m.HandleFunc("POST /{$}", s.onlyTrusted(s.saveSettings))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.ownHost(r.Host) {
			fail(w, 403, "Unknown host name. Use the engine's address, or start the engine with --host.")
			return
		}
		if !s.allowed(r) {
			fail(w, 403, "This web page may not use the engine. Start it with --allow-origin to permit one.")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, bodyLimit)
		if origin := r.Header.Get("Origin"); origin != "" {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
		}
		if r.Method == "OPTIONS" {
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE")
			w.Header().Set("Access-Control-Allow-Headers", r.Header.Get("Access-Control-Request-Headers"))
			w.WriteHeader(204)
			return
		}
		if s.trace {
			log.Print(r.Method, " ", r.URL.Path)
		}
		m.ServeHTTP(w, r)
	})
}

// manifest describes the engine to the editor. The editor's help shows the terms, and so the address in use.
func manifest(address string) map[string]any {
	var m map[string]any
	if err := json.Unmarshal(manifestJSON, &m); err != nil {
		panic(err)
	}
	features := map[string]any{}
	for k, v := range m["supported_features"].(map[string]any) {
		features[k] = v.(map[string]any)["value"]
	}
	delete(m, "command")
	delete(m, "port")
	delete(m, "version")
	m["supported_features"] = features
	m["icon"] = base64.StdEncoding.EncodeToString(orb("aniwaffle", 128))
	m["terms_of_service"] = "Aniwaffleの音声をVOICEVOX互換APIで使うための非公式エンジンです。" +
		"VOICEVOXプロジェクトが提供・承認するものではありません。\n\n" +
		"設定ページ（APIキー、モデル、直前の問題）: [" + address + "](" + address + ")\n\n" +
		"入力した文章は音声生成のためaniwaffle.comに送信され、Aniwaffleのクレジットを使います。\n\n" +
		"利用規約: https://aniwaffle.com/terms.html\n"
	m["update_infos"] = []any{
		map[string]any{"version": version, "descriptions": []string{"音声をパソコンに保存できなかったときの再生で、クレジットが二重にかかることがある問題を修正", "Aniwaffleに音声が残っていないときは、必ずページに表示", "別のポートで起動したときに設定ページを自動で表示", "ヘルプの「エンジンの利用規約」に設定ページへのリンクを追加"}, "contributors": []string{}},
		map[string]any{"version": "0.1.3", "descriptions": []string{"通信が途切れたり混み合ったりしたあとの再生で、クレジットが二重にかかることがある問題を修正", "直前の問題を設定ページに時刻付きで表示"}, "contributors": []string{}},
		map[string]any{"version": "0.1.2", "descriptions": []string{"Macで設定ページが開かない問題を修正", "[NASA]のような括弧付きの言葉を読み上げるように変更", "使えないボイスを一覧から除外", "設定の保存と通信をより安全に変更"}, "contributors": []string{}},
		map[string]any{"version": "0.1.1", "descriptions": []string{"商用利用できるKohana、Miharu、Shihoを一覧の先頭に移動"}, "contributors": []string{}},
		map[string]any{"version": "0.1.0", "descriptions": []string{"最初のバージョン"}, "contributors": []string{}},
	}
	m["dependency_licenses"] = []any{map[string]any{"name": "Go", "version": nil, "license": "BSD-3-Clause", "text": goLicense}}
	return m
}

func (s *server) speakers(w http.ResponseWriter, r *http.Request) {
	if s.onSpeakers != nil {
		s.onSpeakers()
	}
	out := []any{}
	for _, v := range s.list(r.Context(), false) {
		list := []any{}
		for i := range v.styleCount() {
			list = append(list, map[string]any{"name": styles[i].name, "id": v.styleBase() + i, "type": "talk"})
		}
		out = append(out, map[string]any{"name": v.Name, "speaker_uuid": v.uuid(), "styles": list, "version": version,
			"supported_features": map[string]string{"permitted_synthesis_morphing": "NOTHING"}})
	}
	reply(w, out)
}

func (s *server) speakerInfo(w http.ResponseWriter, r *http.Request) {
	for _, v := range s.list(r.Context(), false) {
		if v.uuid() != r.FormValue("speaker_uuid") {
			continue
		}
		picture, samples := "", []string{}
		if r.FormValue("resource_format") == "url" {
			picture, samples = "http://"+r.Host+"/voice.png?id="+url.QueryEscape(v.ID), v.sample()
		} else {
			picture = base64.StdEncoding.EncodeToString(orb(v.ID, 128))
		}
		list := []any{}
		for i := range v.styleCount() {
			list = append(list, map[string]any{"id": v.styleBase() + i, "icon": picture, "voice_samples": samples})
		}
		reply(w, map[string]any{"policy": v.policy(), "portrait": picture, "style_infos": list})
		return
	}
	fail(w, 404, "Unknown speaker_uuid.")
}

func (s *server) requestedStyle(w http.ResponseWriter, r *http.Request) (Voice, string, bool) {
	id, err := strconv.Atoi(r.FormValue("speaker"))
	v, tag, ok := Voice{}, "", false
	if err == nil {
		v, tag, ok = s.style(r.Context(), id)
	}
	if !ok {
		fail(w, 422, "Unknown speaker. GET /speakers lists the style IDs.")
	}
	return v, tag, ok
}

func (s *server) phrases(w http.ResponseWriter, r *http.Request) ([]Phrase, bool) {
	if _, _, ok := s.requestedStyle(w, r); !ok {
		return nil, false
	}
	if !r.Form.Has("text") {
		fail(w, 422, "text is missing.")
		return nil, false
	}
	text, ok := applyDictionary(r.FormValue("text"), s.words())
	if !ok {
		s.tooLong(w, "")
		return nil, false
	}
	return phrases(text), true
}

func (s *server) tooLong(w http.ResponseWriter, line string) {
	e := s.report(&apiError{422, "line_too_long", fmt.Sprintf("A line can have at most %d characters with its style and the readings of the dictionary. Split the line.", textLimit)}, line)
	fail(w, e.status, e.Error())
}

func (s *server) synthesis(w http.ResponseWriter, r *http.Request) {
	voice, tag, ok := s.requestedStyle(w, r)
	if !ok {
		return
	}
	q := AudioQuery{VolumeScale: 1}
	if !readJSON(w, r, &q) {
		return
	}
	if q.OutputSamplingRate == 0 {
		q.OutputSamplingRate = defaultRate
	}
	if q.OutputSamplingRate < 8000 || q.OutputSamplingRate > 192000 {
		fail(w, 422, "outputSamplingRate must be between 8000 and 192000.")
		return
	}
	rate := defaultRate
	if q.OutputSamplingRate == 24000 || q.OutputSamplingRate == 44100 {
		rate = q.OutputSamplingRate
	}
	audio := wave{rate: rate, channels: 1}
	text := speechText(q.text(), tag)
	line := voice.ID + " " + text
	if characters(text) > textLimit {
		s.tooLong(w, line)
		return
	}
	if speakable(text) {
		pcm, err := s.api.speech(r.Context(), text, voice.ID, s.model(), rate)
		if err != nil && err == r.Context().Err() {
			return // nobody is there to read the answer
		}
		if err != nil {
			e := s.report(err, line)
			fail(w, e.status, e.Error())
			return
		}
		audio.samples = pcmSamples(pcm)
		s.played(line)
	}
	channels := 1
	if q.OutputStereo {
		channels = 2
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Write(audio.finish(q.VolumeScale, q.PrePhonemeLength, q.PostPhonemeLength).convert(q.OutputSamplingRate, channels).encode())
}

// notSaved leaves the reason to the log, because it can hold a path with the user's name.
const notSaved = "The change was not saved. The engine's log says why."

func (s *server) saved(w http.ResponseWriter, err error) {
	if err != nil {
		log.Print("could not save the settings: ", err)
		fail(w, 500, notSaved)
		return
	}
	w.WriteHeader(204)
}

func (s *server) putWord(w http.ResponseWriter, r *http.Request) {
	word := Word{Surface: fullWidth(r.FormValue("surface")), Pronunciation: r.FormValue("pronunciation"), Yomi: r.FormValue("pronunciation"),
		Priority: 5, ContextID: 1348, PartOfSpeech: "名詞", PartOfSpeechDetail1: "固有名詞", PartOfSpeechDetail2: "一般",
		PartOfSpeechDetail3: "*", InflectionalType: "*", InflectionalForm: "*", Stem: "*", AccentAssociativeRule: "*"}
	if word.Surface == "" || word.Pronunciation == "" {
		fail(w, 422, "surface and pronunciation are required.")
		return
	}
	if n, err := strconv.Atoi(r.FormValue("priority")); err == nil {
		word.Priority = n
	}
	word.AccentType, _ = strconv.Atoi(r.FormValue("accent_type"))
	count := 0
	for _, p := range phrases(word.Pronunciation) {
		count += len(p.Moras)
	}
	word.MoraCount = &count
	id := r.PathValue("id")
	created := id == ""
	if created {
		b := make([]byte, 16)
		rand.Read(b)
		b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
		id = fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
	}
	err := s.change(func(c *config) { c.Words[id] = word })
	if err == nil && created {
		reply(w, id)
		return
	}
	s.saved(w, err)
}

var page = template.Must(template.New("page").Parse(pageHTML))

func (s *server) page(w http.ResponseWriter, r *http.Request, notice string) {
	s.mu.Lock()
	p := s.problem
	if p.apiError == nil {
		p.apiError = &apiError{}
	}
	data := map[string]any{"Notice": notice, "Problem": p.code, "Status": p.status, "Detail": p.detail, "At": p.at.Format("15:04"), "Flash": s.cfg.Model == flash,
		"Expired": len(s.expired), "Moved": s.moved,
		"HasKey": s.envKey != "" || s.cfg.Key != "", "FromEnv": s.envKey != "", "URL": "http://" + r.Host}
	s.mu.Unlock()
	data["Ja"] = strings.HasPrefix(r.Header.Get("Accept-Language"), "ja") || strings.Contains(r.URL.RawQuery, "ja")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'")
	if err := page.Execute(w, data); err != nil {
		log.Print(err)
	}
}

func (s *server) saveSettings(w http.ResponseWriter, r *http.Request) {
	refuse := func(err error) {
		s.setProblem(problemOf(err))
		s.page(w, r, "")
	}
	err := r.ParseForm()
	key, model := r.PostForm.Get("key"), r.PostForm.Get("model") // an empty key means: keep the one in use
	if err != nil || model != mono && model != flash {
		refuse(&apiError{400, "not_saved", "The form arrived incomplete, or with a model the engine does not know."})
		return
	}
	var voices []Voice
	if key != "" {
		if voices, err = s.api.voices(r.Context(), key); err != nil {
			refuse(err)
			return
		}
	}
	err = s.change(func(c *config) {
		if key != "" {
			c.Key = key
		}
		c.Model = model
	})
	if err != nil {
		log.Print("could not save the settings: ", err)
		refuse(&apiError{500, "not_saved", notSaved})
		return
	}
	if key != "" && s.envKey == "" {
		s.useVoices(voices)
	}
	s.setProblem(nil)
	s.page(w, r, "saved")
}

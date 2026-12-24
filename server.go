package main

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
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

const defaultRate = 48000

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

type server struct {
	api        *client
	origins    []string
	browse     func() // opens the settings page, or nil
	onSpeakers func() // called when a client loads the voices, or nil
	file       string
	envKey     string
	trace      bool

	mu       sync.Mutex
	cfg      config
	problem  string // code of the last problem
	detail   string
	browseAt time.Time

	voiceMu  sync.Mutex
	voices   []Voice
	voicesAt time.Time
}

func newServer(base, configDir, cacheDir, envKey string) *server {
	s := &server{file: filepath.Join(configDir, "config.json"), envKey: envKey, voices: builtIn}
	if b, err := os.ReadFile(s.file); err == nil {
		if err := json.Unmarshal(b, &s.cfg); err != nil {
			log.Fatalf("%s is damaged. Delete it and set the key again.", s.file)
		}
	}
	if s.cfg.Words == nil {
		s.cfg.Words = map[string]Word{}
	}
	s.api = newClient(base, cacheDir, s.key)
	return s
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

// change edits the settings and saves them, readable only by this user.
func (s *server) change(edit func(*config)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	edit(&s.cfg)
	b, _ := json.MarshalIndent(s.cfg, "", "  ")
	if err := os.MkdirAll(filepath.Dir(s.file), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(s.file+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(s.file+".tmp", s.file)
}

// report remembers a problem for the settings page and opens that page.
// The editor itself only says that playback failed, never why.
func (s *server) report(err error) {
	e := &apiError{500, "internal", err.Error()}
	errors.As(err, &e)
	log.Print("problem: ", e)
	s.mu.Lock()
	s.problem, s.detail = e.code, e.detail
	open := s.browse != nil && time.Since(s.browseAt) > 30*time.Second
	if open {
		s.browseAt = time.Now()
	}
	s.mu.Unlock()
	if open {
		s.browse()
	}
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
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<30)).Decode(v); err != nil {
		fail(w, 422, "The request body is not valid JSON for this address.")
		return false
	}
	return true
}

func isLoopback(host string) bool {
	return host == "localhost" || strings.HasSuffix(host, ".localhost") || net.ParseIP(host).IsLoopback()
}

// allowed keeps web pages from spending the user's credits: only local apps may call from a browser.
func (s *server) allowed(origin string) bool {
	u, err := url.Parse(origin)
	return origin == "" || origin == "app://." || slices.Contains(s.origins, origin) ||
		(err == nil && (isLoopback(u.Hostname()) || strings.HasSuffix(u.Scheme, "-extension")))
}

func (s *server) handler() http.Handler {
	m := http.NewServeMux()
	ok := func(path string, v any) {
		m.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) { reply(w, v) })
	}
	ok("GET /version", version)
	ok("GET /core_versions", []string{version})
	ok("GET /engine_manifest", manifest())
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
		s.mu.Lock()
		defer s.mu.Unlock()
		reply(w, s.cfg.Words)
	})
	m.HandleFunc("POST /user_dict_word", s.putWord)
	m.HandleFunc("PUT /user_dict_word/{id}", s.putWord)
	m.HandleFunc("DELETE /user_dict_word/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.saved(w, s.change(func(c *config) { delete(c.Words, r.PathValue("id")) }))
	})
	m.HandleFunc("POST /import_user_dict", func(w http.ResponseWriter, r *http.Request) {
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
	})

	m.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { s.page(w, r, "") })
	m.HandleFunc("POST /{$}", s.saveSettings)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if !s.allowed(origin) {
			fail(w, 403, "This web page may not use the engine. Start it with --allow-origin to permit one.")
			return
		}
		if origin != "" {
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

func manifest() map[string]any {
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
		"入力した文章は音声生成のためaniwaffle.comに送信され、Aniwaffleのクレジットを使います。\n\n" +
		"利用規約: https://aniwaffle.com/terms.html\n"
	m["update_infos"] = []any{
		map[string]any{"version": version, "descriptions": []string{"商用利用できるKohana、Miharu、Shihoを一覧の先頭に移動"}, "contributors": []string{}},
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
	for _, v := range s.list(false) {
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
	for _, v := range s.list(false) {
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
		v, tag, ok = s.style(id)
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
	s.mu.Lock()
	defer s.mu.Unlock()
	return phrases(applyDictionary(r.FormValue("text"), s.cfg.Words)), true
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
	if text := speechText(q.text(), tag); speakable(text) {
		pcm, err := s.api.speech(text, voice.ID, s.model(), rate)
		if err != nil {
			s.report(err)
			e := &apiError{500, "internal", "Something went wrong."}
			errors.As(err, &e)
			fail(w, e.status, e.Error())
			return
		}
		audio.samples = pcmSamples(pcm)
		s.mu.Lock()
		s.problem, s.detail = "", ""
		s.mu.Unlock()
	}
	channels := 1
	if q.OutputStereo {
		channels = 2
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Write(audio.finish(q.VolumeScale, q.PrePhonemeLength, q.PostPhonemeLength).convert(q.OutputSamplingRate, channels).encode())
}

func (s *server) saved(w http.ResponseWriter, err error) {
	if err != nil {
		log.Print("could not save the settings: ", err)
		fail(w, 500, "The settings could not be saved.")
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
	data := map[string]any{"Notice": notice, "Problem": s.problem, "Detail": s.detail, "Flash": s.cfg.Model == flash,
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
	key := strings.TrimSpace(r.PostFormValue("key"))
	if key != "" {
		if _, err := s.api.voices(r.Context(), key); err != nil {
			e := &apiError{500, "internal", err.Error()}
			errors.As(err, &e)
			s.mu.Lock()
			s.problem, s.detail = e.code, e.detail
			s.mu.Unlock()
			s.page(w, r, "")
			return
		}
	}
	err := s.change(func(c *config) {
		if key != "" {
			c.Key = key
		}
		c.Model = mono
		if r.PostFormValue("model") == flash {
			c.Model = flash
		}
	})
	if err != nil {
		s.report(err)
		s.page(w, r, "")
		return
	}
	s.mu.Lock()
	s.problem, s.detail = "", ""
	s.mu.Unlock()
	s.list(true)
	s.page(w, r, "saved")
}

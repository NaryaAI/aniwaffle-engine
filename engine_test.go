package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// The line has to survive the trip through the query exactly, because the query is all that comes back.
func TestQueryCarriesTheLine(t *testing.T) {
	for _, line := range []string{
		"おかえりなさい、先輩。今日も遅かったですね！",
		"<happy>わあ、すごい！？</happy> [laughing] もう一回、やって……",
		"、、最初が読点。", "Hello, world. It's 3.5 km, OK?", "改行\nあり　全角", "きゃっ、ジュースー👨‍👩‍👧か゛", "[笑] <3 \\[x\\]", "",
	} {
		p := phrases(line)
		if got := (AudioQuery{AccentPhrases: p}).text(); got != line {
			t.Errorf("got %q, want %q", got, line)
		}
		for _, x := range p {
			if len(x.Moras) == 0 || x.Accent < 1 {
				t.Errorf("%q has an empty phrase", line)
			}
		}
	}
}

func TestSpeechText(t *testing.T) {
	for _, c := range [][3]string{
		{"こんにちは", "", "こんにちは"},
		{"こんにちは [laughing]", "happy", "<happy>こんにちは [laughing]</happy>"},
		{"<sad>ごめん</sad>", "happy", "<sad>ごめん</sad>"},
		{"<left:near>a</left:near> <happy>", "sad", "<left:near>a</left:near> <happy>"}, // the API explains what is wrong
		{"Read [NASA] today", "happy", `<happy>Read \[NASA] today</happy>`},
		{"a <b>bold</b> [Laughing] <laughing> [happy]", "happy", `<happy>a \<b>bold\</b> \[Laughing] \<laughing> \[happy]</happy>`},
		{`\[laughing] \<happy>`, "sad", `<sad>\[laughing] \<happy></sad>`}, // written as plain text by the user
		{"[笑] <3 a\\b \\[x\\]", "", `\[笑] \<3 a\\b \[x\\]`},
		{"……", "happy", "……"},
		{"\r\nただいま。\r\n\r\nおかえり\u2028ね \v はい\u0085\n", "", "ただいま。 おかえり ね はい"},
	} {
		if got := speechText(c[0], c[1]); got != c[2] {
			t.Errorf("%q with %q: got %q, want %q", c[0], c[1], got, c[2])
		}
	}
}

// The list in text.go is a copy. This one is written by hand, so that a slip there shows.
func TestEveryTagStays(t *testing.T) {
	pairs := strings.Fields("happy sad angry afraid disgusted surprised embarrassed aroused whispering shouting center left:near left:far right:near right:far")
	for _, tag := range pairs {
		if line := "<" + tag + ">あ</" + tag + ">"; speechText(line, "happy") != line {
			t.Error(tag)
		}
	}
	for _, tag := range strings.Fields("sighing gasping panting sniffing laughing groaning crying coughing licking") {
		if line := "[" + tag + "]"; speechText(line, "happy") != "<happy>"+line+"</happy>" {
			t.Error(tag)
		}
	}
	for _, s := range styles[1:] {
		if !slices.Contains(pairs, s.tag) {
			t.Errorf("style %s uses the unknown tag %s", s.name, s.tag)
		}
	}
}

func TestStyleIDsNeverChange(t *testing.T) {
	if n := (Voice{ID: "builtin_voice_062"}).styleBase(); n != 6200 {
		t.Error(n)
	}
	if n := (Voice{ID: "builtin_voice_068"}).styleBase(); n != 6800 {
		t.Error(n)
	}
	if n := (Voice{ID: "variant_example"}).styleBase(); n != 968127500 {
		t.Error(n)
	}
}

// packaged is the version the editor reads from the package.
var packaged = func() string {
	var m struct{ Version string }
	json.Unmarshal(manifestJSON, &m)
	return m.Version
}()

// The editor starts with the first voice, so that one has to be cleared for commercial use, with and without a key.
func TestVoicesForCommercialUseComeFirst(t *testing.T) {
	for _, key := range []string{"", "good"} {
		s, _, _ := setup(t, key)
		var names []string
		for _, v := range s.list(t.Context(), true)[:4] {
			names = append(names, v.Name+" "+v.CommercialUse)
		}
		want := []string{"Kohana allowed", "Miharu allowed", "Shiho allowed"}
		if !slices.Equal(names[:3], want) || strings.Contains(names[3], "allowed") {
			t.Errorf("key %q: %q", key, names)
		}
	}
}

type upstream struct {
	*httptest.Server
	calls atomic.Int32
	mu    sync.Mutex
	last  map[string]any
}

func setup(t *testing.T, key string) (*server, *httptest.Server, *upstream) {
	up := &upstream{}
	up.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good" || r.Header.Get("User-Agent") != userAgent || r.Header.Get("X-Aniwaffle-Client") != "voicevox/"+packaged {
			w.WriteHeader(401)
			io.WriteString(w, `{"code":"unauthorized","detail":"bad key"}`)
			return
		}
		if r.URL.Path == "/v1/voices" {
			list := slices.Clone(builtIn)
			slices.Reverse(list) // the service has its own order
			json.NewEncoder(w).Encode(map[string]any{"voices": list})
			return
		}
		if up.calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(429)
			return
		}
		up.mu.Lock()
		defer up.mu.Unlock()
		up.last = nil
		json.NewDecoder(r.Body).Decode(&up.last)
		w.Header().Set("Content-Type", "audio/pcm;rate=48000;channels=1")
		w.Write(bytes.Repeat([]byte{0, 0x40}, 4800))
	}))
	s := start(t, up.URL, t.TempDir(), key)
	local := httptest.NewServer(s.handler())
	t.Cleanup(func() { local.Close(); up.Close() })
	return s, local, up
}

func start(t *testing.T, base, configDir, key string) *server {
	t.Helper()
	s, err := newServer(base, configDir, t.TempDir(), key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func post(t *testing.T, address string, body []byte, origin string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest("POST", address, bytes.NewReader(body))
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b
}

func TestLineIsPaidForOnce(t *testing.T) {
	_, local, up := setup(t, "good")
	status, query := post(t, local.URL+"/audio_query?speaker=6801&text="+url.QueryEscape("こはなだよ、よろしく！"), nil, "app://.")
	if status != 200 {
		t.Fatal(status, string(query))
	}
	var wait sync.WaitGroup
	for range 3 { // play and export at the same moment
		wait.Go(func() {
			if status, b := post(t, local.URL+"/synthesis?speaker=6801", query, "app://."); status != 200 || string(b[:4]) != "RIFF" {
				t.Error(status, string(b))
			}
		})
	}
	wait.Wait()
	louder := bytes.Replace(query, []byte(`"volumeScale":1`), []byte(`"volumeScale":2`), 1)
	louder = bytes.Replace(louder, []byte(`"outputStereo":false`), []byte(`"outputStereo":true`), 1)
	status, b := post(t, local.URL+"/synthesis?speaker=6801", louder, "")
	header := binary.LittleEndian
	if status != 200 || header.Uint16(b[22:]) != 2 || header.Uint32(b[24:]) != 48000 || len(b) != 44+(4800+2*4800)*2*2 || header.Uint16(b[len(b)/2:]) != 32767 {
		t.Error(status, header.Uint16(b[22:]), header.Uint32(b[24:]), len(b))
	}
	if n := up.calls.Load(); n != 2 { // one 429 and one real answer
		t.Errorf("%d requests", n)
	}
	if up.last["text"] != "<happy>こはなだよ、よろしく！</happy>" || up.last["voice_id"] != "builtin_voice_068" || up.last["model"] != mono {
		t.Error(up.last)
	}
}

func TestKeyPage(t *testing.T) {
	s, local, _ := setup(t, "")
	form := func(v string) string {
		res, err := http.PostForm(local.URL+"/", url.Values{"key": {v}, "model": {flash}})
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	if body := form("wrong"); !strings.Contains(body, "wrong or disabled") || s.key() != "" {
		t.Error("a wrong key must not be saved")
	}
	if body := form("good"); !strings.Contains(body, "Saved.") || strings.Contains(body, `value="good"`) || s.key() != "good" || s.model() != flash {
		t.Error("the key was not saved")
	}
	if info, err := os.Stat(s.file); runtime.GOOS != "windows" && (err != nil || info.Mode().Perm() != 0o600) { // Windows has no file modes
		t.Error("the settings file must be private", err)
	}
}

func TestDictionary(t *testing.T) {
	_, local, _ := setup(t, "")
	status, id := post(t, local.URL+"/user_dict_word?surface=Kohana&pronunciation=コハナ&accent_type=1", nil, "")
	if status != 200 {
		t.Fatal(status)
	}
	_, b := post(t, local.URL+"/audio_query?speaker=6800&text="+url.QueryEscape("Kohanaです<happy>"), nil, "")
	var q AudioQuery
	json.Unmarshal(b, &q)
	if q.text() != "コハナです<happy>" {
		t.Error(q.text())
	}
	var word string
	json.Unmarshal(id, &word)
	req, _ := http.NewRequest("DELETE", local.URL+"/user_dict_word/"+word, nil)
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 204 {
		t.Error("delete failed")
	}
}

func TestConvert(t *testing.T) {
	flat := make([]int16, 48000)
	for i := range flat {
		flat[i] = 1000
	}
	for _, rate := range []int{8000, 16000, 24000, 44100, 96000} {
		w := wave{48000, 1, flat}.convert(rate, 2)
		if len(w.samples) != rate*2 || w.samples[0] != 1000 || w.samples[rate] != 1000 || w.samples[rate*2-1] != 1000 {
			t.Error(rate, len(w.samples))
		}
	}
}

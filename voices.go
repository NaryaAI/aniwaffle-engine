package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	_ "embed"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"image"
	"image/color"
	"image/png"
	"log"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Voice struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Capabilities  []string `json:"capabilities"`
	CommercialUse string   `json:"commercial_use"`
	OutputFormats []string `json:"output_formats"` // nil if the API does not say
}

// speaks reports whether the voice can be used here. The list also holds voices of other suppliers. They
// refuse Waffle models, and they lack a format this engine asks for.
func (v Voice) speaks() bool {
	return v.OutputFormats == nil || slices.Contains(v.OutputFormats, "pcm_24000") && slices.Contains(v.OutputFormats, "pcm_48000")
}

// The built-in voices, so the editor can start before a key is set.
//
//go:embed voices.json
var builtInJSON []byte

var builtIn = func() (v []Voice) {
	if err := json.Unmarshal(builtInJSON, &v); err != nil {
		panic(err)
	}
	return v
}()

// A style wraps the whole line in one tag. The position is part of the style ID, so only append.
var styles = []struct{ name, tag string }{
	{"ノーマル", ""},
	{"喜び", "happy"},
	{"悲しみ", "sad"},
	{"怒り", "angry"},
	{"驚き", "surprised"},
	{"恐れ", "afraid"},
	{"照れ", "embarrassed"},
	{"ささやき", "whispering"},
	{"叫び", "shouting"},
}

func (v Voice) isBuiltIn() bool { return strings.HasPrefix(v.ID, "builtin_voice_") }

func (v Voice) styleCount() int {
	if slices.Contains(v.Capabilities, "voice_tags") {
		return len(styles)
	}
	return 1
}

// styleBase must never change for a voice: projects and other tools save these numbers.
// builtin_voice_062 is 6200 to 6208. Workspace voices get a number from a hash of their ID.
func (v Voice) styleBase() int {
	if n, err := strconv.Atoi(strings.TrimPrefix(v.ID, "builtin_voice_")); v.isBuiltIn() && err == nil && n < 100000 {
		return n * 100
	}
	h := fnv.New32a()
	h.Write([]byte(v.ID))
	return int(h.Sum32()%20_000_000+100_000) * 100 // stays below 2^31
}

func (v Voice) uuid() string {
	h := sha1.Sum([]byte("aniwaffle-voice:" + v.ID))
	h[6], h[8] = h[6]&0x0f|0x50, h[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", h[:4], h[4:6], h[6:8], h[8:10], h[10:16])
}

func (v Voice) policy() string {
	use := "この音声の商用利用については定めがありません。Aniwaffleの利用規約を確認してください。"
	switch v.CommercialUse {
	case "allowed":
		use = "商用利用できる音声です。商用利用には、生成時に有料プランが必要です。"
	case "prohibited":
		use = "この音声は商用利用できません。"
	}
	return "# " + v.Name + "\n\n" + use + "\n\nFreeプランで生成した音声は個人利用に限ります。\n\n" +
		"https://aniwaffle.com/docs/voices\n"
}

// sample is the public listening sample of a built-in voice.
func (v Voice) sample() []string {
	if !v.isBuiltIn() {
		return []string{}
	}
	return []string{"https://aniwaffle.com/voice-previews/" + strings.ToLower(v.Name) + ".wav"}
}

// place puts the voices for commercial use first, so the editor opens with Kohana, then the other built-in
// voices, then the workspace's own. The order is free to change: projects save style IDs, not places.
func (v Voice) place() int {
	if i := slices.Index([]string{"builtin_voice_068", "builtin_voice_067", "builtin_voice_069"}, v.ID); i >= 0 {
		return i
	}
	if v.isBuiltIn() {
		return 3
	}
	return 4
}

// voiceFetch is one request for the voice list. Everyone who needs the list meanwhile waits for it.
type voiceFetch struct {
	key  string
	done chan struct{}
}

// useVoices replaces the list. A request for it that still runs may belong to another key and no longer counts.
func (s *server) useVoices(v []Voice) {
	s.voiceMu.Lock()
	defer s.voiceMu.Unlock()
	s.voices, s.voicesAt, s.fetch = v, time.Now(), nil
}

// list returns the voices in the order of place. voiceMu is never held while the network is used.
func (s *server) list(ctx context.Context, refresh bool) []Voice {
	key := s.key()
	s.voiceMu.Lock()
	if key == "" || !refresh && time.Since(s.voicesAt) <= time.Minute {
		defer s.voiceMu.Unlock()
		return s.voices
	}
	f := s.fetch
	if f == nil || f.key != key {
		f = &voiceFetch{key, make(chan struct{})}
		s.fetch = f
		go func() {
			defer close(f.done)
			v, err := s.api.voices(context.Background(), key)
			if err != nil {
				log.Print("using the last known voice list: ", err)
			}
			s.voiceMu.Lock()
			defer s.voiceMu.Unlock()
			if s.fetch != f { // the key was changed meanwhile
				return
			}
			s.fetch, s.voicesAt = nil, time.Now()
			if err == nil {
				s.voices = v
			}
		}()
	}
	s.voiceMu.Unlock()
	select {
	case <-f.done:
	case <-ctx.Done():
	}
	s.voiceMu.Lock()
	defer s.voiceMu.Unlock()
	return s.voices
}

// style asks the API for the voices only if the ID is unknown, so a known voice speaks without waiting for the list.
func (s *server) style(ctx context.Context, id int) (v Voice, tag string, ok bool) {
	s.voiceMu.Lock()
	known := s.voices
	s.voiceMu.Unlock()
	for _, voices := range []func() []Voice{func() []Voice { return known }, func() []Voice { return s.list(ctx, true) }} {
		for _, v := range voices() {
			if n := id - v.styleBase(); n >= 0 && n < v.styleCount() {
				return v, styles[n].tag, true
			}
		}
	}
	return v, "", false
}

// orb draws a voice's picture: a soft ball whose two colours come from the voice ID.
func orb(id string, size int) []byte {
	h := fnv.New32a()
	h.Write([]byte(id))
	seed := h.Sum32()
	for range 2 { // IDs that differ only in the last digit get different colours
		seed = (seed ^ seed>>16) * 0x45d9f3b
	}
	seed ^= seed >> 16
	hue, next := float64(seed%360), float64(seed%360+40+seed>>9%80)
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	r := float64(size) * 0.44
	for y := range size {
		for x := range size {
			dx, dy := float64(x)-float64(size)/2+.5, float64(y)-float64(size)/2+.5
			t := (float64(x) + float64(y)) / float64(2*size)
			c := hsl(hue+(next-hue)*t, .7-.1*t, .85-.13*t)
			c.A = uint8(255 * min(max(r-math.Hypot(dx, dy)+.5, 0), 1))
			img.SetNRGBA(x, y, c)
		}
	}
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}

func hsl(h, s, l float64) color.NRGBA {
	f := func(n float64) uint8 {
		k := math.Mod(n+h/30, 12)
		return uint8(255 * (l - s*min(l, 1-l)*max(-1, min(k-3, 9-k, 1))))
	}
	return color.NRGBA{f(0), f(8), f(4), 255}
}

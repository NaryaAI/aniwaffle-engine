package main

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"
)

// The editor asks for an AudioQuery and later sends back only that query, never the text.
// So the query carries the text itself: every mora holds a piece of the original writing,
// and joining the pieces gives the line to speak. Editing a phrase's reading in the editor
// therefore changes what is spoken. Accent, pitch and length values are placeholders.

type Mora struct {
	Text            string   `json:"text"`
	Consonant       *string  `json:"consonant"`
	ConsonantLength *float64 `json:"consonant_length"`
	Vowel           string   `json:"vowel"`
	VowelLength     float64  `json:"vowel_length"`
	Pitch           float64  `json:"pitch"`
}

type Phrase struct {
	Moras           []Mora `json:"moras"`
	Accent          int    `json:"accent"`
	PauseMora       *Mora  `json:"pause_mora"`
	IsInterrogative bool   `json:"is_interrogative"`
}

type AudioQuery struct {
	AccentPhrases      []Phrase `json:"accent_phrases"`
	SpeedScale         float64  `json:"speedScale"`
	PitchScale         float64  `json:"pitchScale"`
	IntonationScale    float64  `json:"intonationScale"`
	VolumeScale        float64  `json:"volumeScale"`
	PrePhonemeLength   float64  `json:"prePhonemeLength"`
	PostPhonemeLength  float64  `json:"postPhonemeLength"`
	PauseLength        *float64 `json:"pauseLength"`
	PauseLengthScale   float64  `json:"pauseLengthScale"`
	OutputSamplingRate int      `json:"outputSamplingRate"`
	OutputStereo       bool     `json:"outputStereo"`
	Kana               string   `json:"kana"`
}

const textLimit = 20000 // characters the API takes in one request

// The tags of the Waffle models, from packages/schema/src/waffle-tts-tags.ts of Aniwaffle. A pair wraps
// words in angle brackets, a sound stands alone in square brackets. Everything else in brackets is text.
const (
	pairPattern  = `</?(?:happy|sad|angry|afraid|disgusted|surprised|embarrassed|aroused|whispering|shouting|center|(?:left|right):(?:near|far))>`
	soundPattern = `\[(?:sighing|gasping|panting|sniffing|laughing|groaning|crying|coughing|licking)\]`
	escPattern   = `\\[\[<\\]` // \[ \< and \\ are how a user writes the plain character
)

var (
	controlRE = regexp.MustCompile(escPattern + `|` + pairPattern + `|` + soundPattern)
	literalRE = regexp.MustCompile(escPattern + `|` + pairPattern + `|` + soundPattern + `|[\[<\\]`)
	tokenRE   = regexp.MustCompile(`(?s)` + escPattern + `|` + pairPattern + `|` + soundPattern + `|[A-Za-z0-9]+(?:['’.,-][A-Za-z0-9]+)*|\s+|.`)
	breakRE   = regexp.MustCompile(`\s*[\n\v\f\r\x{85}\x{2028}\x{2029}]\s*`)
)

// isTag tells a tag from the other pieces that the patterns above find: escapes, words and single characters.
func isTag(token string) bool { return len(token) > 2 && (token[0] == '<' || token[0] == '[') }

func hasTag(text string, kind byte) bool {
	return slices.ContainsFunc(controlRE.FindAllString(text, -1), func(t string) bool { return isTag(t) && t[0] == kind })
}

// characters counts like the API, which takes an emoji for two.
func characters(text string) (n int) {
	for _, r := range text {
		n += utf16.RuneLen(r)
	}
	return n
}

const vowelRows = "aあかさたなはまやらわがざだばぱぁゃゎアカサタナハマヤラワガザダバパァャヮ" +
	"\x00iいきしちにひみりぎじぢびぴぃイキシチニヒミリギジヂビピィ" +
	"\x00uうくすつぬふむゆるぐずづぶぷぅゅウクスツヌフムユルグズヅブプゥュヴ" +
	"\x00eえけせてねへめれげぜでべぺぇエケセテネヘメレゲゼデベペェ" +
	"\x00oおこそとのほもよろをごぞどぼぽぉょオコソトノホモヨロヲゴゾドボポォョ" +
	"\x00NんンN\x00clっッ"

var vowels = func() map[rune]string {
	m := map[rune]string{}
	for _, row := range strings.Split(vowelRows, "\x00") {
		v := row[:1]
		if strings.HasPrefix(row, "cl") {
			v = "cl"
		}
		for _, r := range row[len(v):] {
			m[r] = v
		}
	}
	return m
}()

func joinsPrevious(r rune) bool {
	return strings.ContainsRune("ぁぃぅぇぉゃゅょゎァィゥェォャュョヮ\u200d", r) || unicode.Is(unicode.M, r)
}

// phrases splits text into the pieces the editor shows. query.text() is its exact inverse.
func phrases(text string) []Phrase {
	out := []Phrase{}
	cur := Phrase{Accent: 1}
	ended := false // the phrase already ends in 。！？
	hiragana := false
	vowel := "a"
	flush := func() {
		if len(cur.Moras) > 0 {
			out = append(out, cur)
		}
		cur, ended, hiragana = Phrase{Accent: 1}, false, false
	}
	add := func(t, v string, seconds, pitch float64) {
		cur.Moras = append(cur.Moras, Mora{Text: t, Vowel: v, VowelLength: seconds, Pitch: pitch})
	}
	for _, tok := range tokenRE.FindAllString(text, -1) {
		r := []rune(tok)[0]
		n := len(cur.Moras)
		tag := isTag(tok)
		closing := strings.HasPrefix(tok, "</")
		switch {
		case (unicode.IsSpace(r) || joinsPrevious(r)) && n > 0:
			cur.Moras[n-1].Text += tok
			if v, ok := vowels[r]; ok {
				vowel, cur.Moras[n-1].Vowel = v, v
			}
		case closing && n > 0:
			add(tok, "pau", 0, 0)
		case r == '、' && n > 0 && !ended:
			cur.PauseMora = &Mora{Text: "、", Vowel: "pau", VowelLength: 0.3}
			flush()
		case strings.ContainsRune("。．！？!?…", r) && n > 0:
			add(tok, "pau", 0.1, 0)
			cur.IsInterrogative = cur.IsInterrogative || r == '？' || r == '?'
			ended = true
		default:
			isHira := unicode.Is(unicode.Hiragana, r)
			if ended || (hiragana && !isHira && r != 'ー' && !tag && unicode.IsLetter(r) && n >= 3) {
				flush()
			}
			hiragana = isHira
			switch {
			case tag:
				add(tok, "pau", 0, 0)
			case r == 'ー':
				add(tok, vowel, 0.13, 5.5)
			case vowels[r] != "" && r != 'N':
				vowel = vowels[r]
				add(tok, vowel, 0.13, 5.5)
			case r < 128:
				add(tok, "a", 0.08*float64(len(tok)), 5.5)
			default:
				vowel = "a"
				add(tok, "a", 0.22, 5.5) // kanji: the reading is not known here
			}
		}
	}
	flush()
	return out
}

func (q AudioQuery) text() string {
	var b strings.Builder
	for _, p := range q.AccentPhrases {
		for _, m := range p.Moras {
			b.WriteString(m.Text)
		}
		if p.PauseMora != nil {
			b.WriteString(p.PauseMora.Text)
		}
	}
	return b.String()
}

// speechText turns the editor's line into what the API receives. Waffle's tags stay. Any other [, < or \
// is escaped, so that "[NASA]" is spoken instead of being refused as an unknown tag.
func speechText(text, tag string) string {
	text = strings.TrimSpace(breakRE.ReplaceAllString(text, " ")) // a line break can be spoken as an extra sound
	text = literalRE.ReplaceAllStringFunc(text, func(t string) string {
		if len(t) == 1 {
			return `\` + t
		}
		return t
	})
	// The style adds one tag around the line. A line with its own paired tags is left as written.
	if tag != "" && !hasTag(text, '<') && speakable(text) {
		return "<" + tag + ">" + text + "</" + tag + ">"
	}
	return text
}

// speakable reports whether a line has anything to say, so "……" does not cost a request.
func speakable(text string) bool {
	return hasTag(text, '<') || hasTag(text, '[') || strings.ContainsFunc(text, func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsNumber(r)
	})
}

func fullWidth(s string) string {
	return strings.Map(func(r rune) rune {
		if r > 0x20 && r < 0x7f {
			return r + 0xfee0
		}
		return r
	}, s)
}

// applyDictionary replaces each registered word with its reading, outside tags. Of several words at one
// place the longest wins, then the one with the higher priority, then the lower ID. ok is false when the
// result is longer than a line may be, which short text with long readings can become.
func applyDictionary(text string, words map[string]Word) (result string, ok bool) {
	type entry struct {
		id, reading string
		surface     []rune
		priority    int
	}
	byStart := map[rune][]entry{}
	for id, w := range words {
		if s := []rune(fullWidth(w.Surface)); len(s) > 0 && w.Pronunciation != "" {
			byStart[s[0]] = append(byStart[s[0]], entry{id, w.Pronunciation, s, w.Priority})
		}
	}
	for _, list := range byStart {
		slices.SortFunc(list, func(a, b entry) int {
			return cmp.Or(len(b.surface)-len(a.surface), cmp.Compare(b.priority, a.priority), strings.Compare(a.id, b.id))
		})
	}
	var out strings.Builder
	replace := func(plain string) {
		src := []rune(plain)
		wide := []rune(fullWidth(plain)) // same length as src
	next:
		for i := 0; i < len(src) && out.Len() <= 4*textLimit; { // no character has more than 4 bytes
			for _, e := range byStart[wide[i]] {
				if i+len(e.surface) <= len(wide) && slices.Equal(wide[i:i+len(e.surface)], e.surface) {
					out.WriteString(e.reading)
					i += len(e.surface)
					continue next
				}
			}
			out.WriteRune(src[i])
			i++
		}
	}
	last := 0
	for _, m := range controlRE.FindAllStringIndex(text, -1) {
		if !isTag(text[m[0]:m[1]]) {
			continue
		}
		replace(text[last:m[0]])
		out.WriteString(text[m[0]:m[1]])
		last = m[1]
	}
	replace(text[last:])
	return out.String(), characters(out.String()) <= textLimit
}

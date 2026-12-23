package main

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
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

const tagPattern = `</?[A-Za-z][A-Za-z:_-]*>|\[[A-Za-z][A-Za-z:_-]*\]`

var (
	tagRE     = regexp.MustCompile(tagPattern)
	pairedRE  = regexp.MustCompile(`</?[A-Za-z][A-Za-z:_-]*>`)
	tokenRE   = regexp.MustCompile(`(?s)\\[\[<\\]|` + tagPattern + `|[A-Za-z0-9]+(?:['’.,-][A-Za-z0-9]+)*|\s+|.`)
	breakRE   = regexp.MustCompile(`\s*[\n\v\f\r\x{85}\x{2028}\x{2029}]\s*`)
	literalRE = regexp.MustCompile(`(?s)\\[\[<\\]|` + tagPattern + `|.`)
)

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
		isTag := tagRE.MatchString(tok)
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
			if ended || (hiragana && !isHira && r != 'ー' && !isTag && unicode.IsLetter(r) && n >= 3) {
				flush()
			}
			hiragana = isHira
			switch {
			case isTag:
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

// speechText turns the editor's line into what the API receives. Tags pass through untouched.
// A bracket that is not shaped like a tag, such as [笑] or <3, is escaped so it cannot break the line.
func speechText(text, tag string) string {
	text = strings.TrimSpace(breakRE.ReplaceAllString(text, " ")) // a line break can be spoken as an extra sound
	text = literalRE.ReplaceAllStringFunc(text, func(t string) string {
		if t == "[" || t == "<" || t == `\` {
			return `\` + t
		}
		return t
	})
	// The style adds one tag around the line. A line with its own tags is left as written.
	if tag != "" && !pairedRE.MatchString(text) && speakable(text) {
		return "<" + tag + ">" + text + "</" + tag + ">"
	}
	return text
}

// speakable reports whether a line has anything to say, so "……" does not cost a request.
func speakable(text string) bool {
	return tagRE.MatchString(text) || strings.ContainsFunc(text, func(r rune) bool {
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

// applyDictionary replaces each registered word with its reading, longest word first, outside tags.
func applyDictionary(text string, words map[string]Word) string {
	list := make([]Word, 0, len(words))
	for _, w := range words {
		if w.Surface != "" && w.Pronunciation != "" {
			list = append(list, w)
		}
	}
	if len(list) == 0 {
		return text
	}
	sort.Slice(list, func(i, j int) bool {
		if len(list[i].Surface) != len(list[j].Surface) {
			return len(list[i].Surface) > len(list[j].Surface)
		}
		return list[i].Surface < list[j].Surface
	})
	replace := func(plain string) string {
		src := []rune(plain)
		wide := []rune(fullWidth(plain)) // same length as src
		var b strings.Builder
	next:
		for i := 0; i < len(src); {
			for _, w := range list {
				s := []rune(fullWidth(w.Surface))
				if i+len(s) <= len(wide) && string(wide[i:i+len(s)]) == string(s) {
					b.WriteString(w.Pronunciation)
					i += len(s)
					continue next
				}
			}
			b.WriteRune(src[i])
			i++
		}
		return b.String()
	}
	var b strings.Builder
	last := 0
	for _, m := range tagRE.FindAllStringIndex(text, -1) {
		b.WriteString(replace(text[last:m[0]]))
		b.WriteString(text[m[0]:m[1]])
		last = m[1]
	}
	b.WriteString(replace(text[last:]))
	return b.String()
}

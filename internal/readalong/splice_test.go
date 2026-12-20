package readalong

import (
	"math"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// joined is words run together as the pieces came.
func joined(words []Word) string {
	var b strings.Builder
	for _, w := range words {
		b.WriteString(w.W)
	}
	return b.String()
}

// A word that a heal window's edge cuts comes out whole, once, and what the patch heard
// of its half goes. The first cases are whisper.cpp's own pieces (tiny.en, LibriVox's
// "The Sphinx Without a Secret"), the looped words between their edges left out.
func TestBookWordsAtAWindowsEdges(t *testing.T) {
	for _, tc := range []struct {
		name       string
		start, end float64
		words      []Word
		patch      []Word
		want       string
	}{
		{"half a word at both edges", 11.5, 30.29,
			[]Word{{" announced", 11.13, 11.15}, {" Lady", 11.15, 11.42}, {" Ar", 11.43, 11.57}, {"roy", 11.57, 11.78}, {".", 11.78, 11.97}, {" I", 12, 12.3},
				{" Ar", 30.23, 30.35}, {"roy", 30.35, 30.54}, {".\"", 30.54, 31}, {" She", 31.04, 31.28}},
			[]Word{{" royal", 11.5, 11.97}, {".", 12.63, 12.71}, {" It", 12.72, 12.85}, {" was", 12.85, 13.02}, {" ago", 29.87, 30.16}, {",", 30.16, 30.17}, {" Lydia", 30.28, 30.28}},
			` announced Lady Arroy. It was ago, Arroy." She`},
		{"its half heard as another word", 23.89, 38.5,
			[]Word{{" Lady", 23.45, 23.7}, {" Al", 23.75, 23.86}, {"roy", 23.9, 24.1}, {".\"", 24.12, 24.38}, {" I", 24.39, 24.62}},
			[]Word{{" boy", 23.89, 24.34}, {".", 24.77, 24.89}, {" I", 24.89, 25.01}, {" said", 25.01, 25.47}},
			` Lady Alroy." I said`},
		{"its half heard as two words, and one the patch has whole", 20.575, 31.82,
			[]Word{{" a", 20.35, 20.44}, {" Mar", 20.44, 20.66}, {"il", 20.71, 20.91}, {"ab", 20.91, 21.09}, {"one", 21.1, 21.34}, {" I", 21.4, 21.5},
				{" Lady", 31.42, 31.73}, {" Al", 31.73, 31.88}, {"roy", 31.91, 32.16}, {",", 32.16, 32.23}, {" deeply", 32.23, 32.48}},
			[]Word{{" a", 20.575, 20.705}, {" bone", 20.705, 21.115}, {" road", 21.115, 21.755}, {" Lady", 30.855, 31.235}, {" Al", 31.235, 31.395}, {"roy", 31.395, 31.525}, {".", 31.715, 31.765}},
			" a Marilabone road Lady Alroy. deeply"},
		{"the end's half heard as another word", 17.5, 42.09,
			[]Word{{" so", 41.68, 41.8}, {" honour", 41.82, 42.36}, {"able", 42.36, 42.64}, {".", 42.64, 42.9}, {" We", 42.92, 43.1}},
			[]Word{{" spirited", 40.77, 41.13}, {",", 41.13, 41.31}, {" and", 41.31, 41.53}, {" so", 41.58, 41.75}, {" on", 41.75, 42.06}, {".", 42.06, 42.06}},
			" spirited, and so honourable. We"},
		{"a full stop past the edge", 27.5, 46.5,
			[]Word{{" Lady", 26.95, 27.15}, {" Al", 27.16, 27.32}, {"roy", 27.32, 27.49}, {".", 27.6, 27.9}, {" I", 28, 28.3}},
			[]Word{{" She", 27.5, 27.79}, {" had", 27.79, 28.08}},
			" Lady Alroy. She had"},
		{"words both have at the end", 27.5, 46.5,
			[]Word{{" \"", 46.08, 46.12}, {"You", 46.39, 46.41}, {" went", 46.41, 46.79}, {" to", 46.82, 47.02}, {" the", 47.03, 47.06}, {" street", 47.06, 47.2}},
			[]Word{{" you", 46.1, 46.22}, {" went", 46.22, 46.38}, {" to", 46.38, 46.46}, {" the", 46.46, 46.5}},
			" you went to the street"},
		{"the next sentence is not its half", 20, 40,
			[]Word{{" hands", 19.4, 19.8}, {" warm", 19.85, 20.1}, {"ly", 20.1, 20.5}, {".", 20.5, 20.6}},
			[]Word{{" At", 20, 20.3}, {" Oxford", 20.4, 20.9}},
			" hands warmly. At Oxford"},

		{"a word both have at the start", 20, 40,
			[]Word{{" nearly", 19.3, 19.7}, {" ten", 19.75, 19.98}, {" years", 20.1, 20.4}},
			[]Word{{" ten", 20, 20.15}, {" years", 20.15, 20.45}, {" before", 20.5, 20.9}},
			" nearly ten years before"},
		{"the patch has the cut word at the start", 20, 40,
			[]Word{{" were", 19.5, 19.7}, {" tro", 19.8, 20.1}, {"tting", 20.1, 20.4}},
			[]Word{{" trotting", 20, 20.4}, {" down", 20.4, 20.6}},
			" were trotting down"},
		{"the patch has the word before it too", 20, 40,
			[]Word{{" we", 19.3, 19.5}, {" were", 19.6, 19.85}, {" tro", 19.9, 20.1}, {"tting", 20.1, 20.4}},
			[]Word{{" were", 20, 20.1}, {" trotting", 20.1, 20.4}, {" down", 20.4, 20.6}},
			" we were trotting down"},
		{"the patch heard nothing of the cut word", 20, 40,
			[]Word{{" the", 19.5, 19.7}, {" bou", 19.8, 20.1}, {"levard", 20.1, 20.9}, {" in", 20.95, 21.1}},
			[]Word{{" in", 20.3, 20.6}, {" the", 20.6, 20.8}},
			" the boulevard in the"},
		{"a word of one piece", 20, 40,
			[]Word{{" Lady", 19.3, 19.7}, {" Alroy", 19.75, 20.4}, {" I", 20.5, 20.6}},
			[]Word{{" boy", 20, 20.35}, {" I", 20.5, 20.6}},
			" Lady Alroy I"},
		{"a word of one piece that only touches the edge", 20, 40,
			[]Word{{" not", 19.5, 19.9}, {" believe", 19.95, 20.6}},
			[]Word{{" it", 20, 20.3}, {" was", 20.4, 20.6}},
			" not believe it was"},
		{"a dash after the half", 20, 40,
			[]Word{{" Al", 19.8, 20.1}, {"roy", 20.1, 20.5}},
			[]Word{{" boy-", 20, 20.4}, {"like", 20.5, 20.8}},
			" Alroy like"},
		{"its half with the next sentence's capital", 20, 40,
			[]Word{{" best", 19.4, 19.6}, {" lod", 19.7, 20}, {"ger", 20, 20.4}, {".", 20.4, 20.5}},
			[]Word{{" Bodger", 20, 20.3}, {",", 20.3, 20.4}, {" she", 20.5, 20.7}},
			" best lodger. she"},
		{"the word after its half, timed early", 20, 40,
			[]Word{{" grew", 19.2, 19.5}, {" dread", 19.6, 20}, {"fully", 20, 20.9}},
			[]Word{{" fully", 20, 20.3}, {" white", 20.3, 20.6}},
			" grew dreadfully white"},
		{"the word before the end's half, timed late", 20, 40,
			[]Word{{" arm", 39.7, 39.95}, {"chair", 40.05, 40.4}},
			[]Word{{" into", 39.2, 39.5}, {" an", 39.6, 39.75}, {" arm", 39.75, 39.98}},
			" into an armchair"},
		{"the end's half timed early", 20, 40,
			[]Word{{" cla", 39.8, 39.98}, {"sped", 40, 40.3}},
			[]Word{{" silver", 39, 39.4}, {" clay", 39.55, 39.75}, {".", 39.75, 39.8}},
			" silver clasped"},
		{"no more than two words for a half", 20, 40,
			[]Word{{" occasio", 39.5, 39.98}, {"n", 40.02, 40.2}, {" to", 40.3, 40.4}},
			[]Word{{" ever", 39, 39.2}, {" had", 39.3, 39.5}, {" a", 39.5, 39.6}, {" cake", 39.6, 39.9}},
			" ever had occasion to"},
		{"the same full stop", 20, 40,
			[]Word{{" Al", 19.7, 19.9}, {"roy", 19.9, 19.98}, {".", 20.1, 20.2}},
			[]Word{{".", 20, 20.1}, {" She", 20.3, 20.5}},
			" Alroy. She"},
		{"a patch's word timed after the cut word's start", 20, 40,
			[]Word{{" a", 39.3, 39.5}, {" mar", 39.6, 39.65}, {"vel", 40.05, 40.3}, {" of", 40.4, 40.5}},
			[]Word{{" such", 39.3, 39.5}, {" a", 39.7, 39.8}},
			" such a marvel of"},

		{"a word with little of it inside the window's end", 20, 40,
			[]Word{{" I", 39.3, 39.5}, {" love", 39.94, 40.3}, {" her", 40.3, 40.5}},
			[]Word{{" how", 39.2, 39.4}, {" I", 39.6, 39.9}},
			" how I love her"},
		{"a word of one piece that the patch has", 20, 40,
			[]Word{{" to", 19.5, 19.9}, {" consider", 19.95, 20.5}, {" what", 20.6, 20.9}},
			[]Word{{" consider", 20, 20.4}, {" what", 20.4, 20.6}},
			" to consider what"},
		{"the word before a half of one piece", 20, 40,
			[]Word{{" loop", 39, 39.5}, {" marvellous", 39.7, 40.4}},
			[]Word{{" not", 39.2, 39.48}, {" so", 39.48, 39.7}, {" mar", 39.7, 39.98}},
			" not so marvellous"},
		{"the word before a half not heard", 20, 40,
			[]Word{{" loop", 39, 39.5}, {" loo", 39.9, 40.05}, {"ped", 40.05, 40.3}},
			[]Word{{" silver", 39.2, 39.5}, {" tissue", 39.6, 39.88}},
			" silver tissue looped"},
		{"a word after the half, too long for the rest of it", 20, 40,
			[]Word{{" dreadfully", 19.4, 20.9}, {" loop", 20.95, 21.5}},
			[]Word{{" fully", 20, 20.3}, {" white", 20.3, 20.6}},
			" dreadfully white"},
		{"punctuation on its own over the edge", 20, 40,
			[]Word{{" said", 19.4, 19.7}, {" -", 19.8, 20.2}, {" loop", 20.5, 21}},
			[]Word{{" he", 20, 20.15}, {" went", 20.2, 20.4}},
			" said - he went"},
		{"an opening quote inside the window, its word past it", 20, 40,
			[]Word{{" loop", 39, 39.4}, {" \"", 39.6, 39.9}, {"You", 40.1, 40.4}, {" went", 40.4, 40.6}},
			[]Word{{" he", 39.3, 39.6}, {" said", 39.7, 39.95}},
			" he said \"You went"},
		{"a dash between the half and the word before it", 20, 40,
			[]Word{{" so", 39.4, 39.6}, {"—", 39.6, 39.65}, {" honour", 39.7, 40.1}, {"able", 40.1, 40.4}},
			[]Word{{" and", 39.2, 39.4}, {" so", 39.5, 39.75}},
			" and so honourable"},

		// Words said twice are the same words on both sides of an edge too.
		{"a word said again over the end", 20, 40,
			[]Word{{" no", 39.5, 39.7}, {" no", 39.8, 40.2}, {" more", 40.3, 40.5}},
			[]Word{{" said", 39.2, 39.4}, {" no", 39.5, 39.7}},
			" said no no more"},
		{"a word said again after a dash the patch has not", 20, 40,
			[]Word{{" no", 39.4, 39.7}, {"—", 39.7, 39.75}, {"no", 39.85, 40.2}, {" more", 40.3, 40.5}},
			[]Word{{" said", 39.2, 39.4}, {" no", 39.5, 39.7}},
			" said no no more"},
		{"a word said again over the start", 20, 40,
			[]Word{{" said", 19.4, 19.7}, {" no", 19.8, 20.2}, {" no", 20.3, 20.5}},
			[]Word{{" no", 20.3, 20.5}, {" more", 20.5, 20.7}},
			" said no no more"},
		{"a word said again after another", 20, 40,
			[]Word{{" loop", 39, 39.5}, {" the", 39.85, 40.15}, {" end", 40.15, 40.4}},
			[]Word{{" in", 39.1, 39.3}, {" the", 39.3, 39.45}, {" very", 39.45, 39.63}},
			" in the very the end"},
		{"a word said again", 20, 40,
			[]Word{{" no", 39.2, 39.4}, {" no", 39.6, 39.8}, {" no", 40.05, 40.2}, {" more", 40.3, 40.5}},
			[]Word{{" said", 38.8, 39}, {" no", 39.2, 39.4}, {" no", 39.6, 39.8}},
			" said no no no more"},
		{"a word said again after a loop", 20, 40,
			[]Word{{" story", 39.2, 39.5}, {" no", 39.6, 39.8}, {" no", 40.05, 40.2}, {" more", 40.3, 40.5}},
			[]Word{{" said", 38.8, 39}, {" no", 39.4, 39.6}, {" no", 39.7, 39.9}},
			" said no no no more"},
		{"a word said again later", 20, 40,
			[]Word{{" no", 39.6, 39.8}, {" never", 41, 41.4}, {" more", 41.5, 41.8}},
			[]Word{{" no", 39.6, 39.8}, {" never", 39.8, 40}},
			" no never never more"},
		{"a phrase said again", 20, 40,
			[]Word{{" went", 39, 39.1}, {" to", 39.1, 39.2}, {" him", 39.2, 39.4}, {" went", 39.45, 39.6}, {" to", 40, 40.1}, {" him", 40.1, 40.3}, {" twice", 40.3, 40.5}},
			[]Word{{" went", 39.1, 39.3}, {" to", 39.6, 39.7}, {" him", 39.7, 39.95}},
			" went to him to him twice"},
		{"a phrase after a loop", 20, 40,
			[]Word{{" story", 39.6, 39.9}, {" to", 40, 40.1}, {" him", 40.1, 40.3}, {" twice", 40.3, 40.5}},
			[]Word{{" went", 39.1, 39.3}, {" to", 39.6, 39.7}, {" him", 39.7, 39.95}},
			" went to him to him twice"},

		{"a patch in a script without spaces", 20, 40,
			[]Word{{" Al", 19.7, 20}, {"roy", 20, 20.5}, {" Lady", 39.4, 39.7}, {" Al", 39.8, 40}, {"roy", 40, 40.3}},
			[]Word{{" 私", 20, 20.2}, {"は", 20.2, 20.4}, {"東京", 39.7, 39.98}},
			" Alroy 私は東京 Alroy"},
		{"Japanese", 20, 40,
			[]Word{{" 私", 19.5, 19.8}, {"たち", 19.8, 20.3}, {"は", 20.3, 20.5}, {"東京", 39.7, 40.3}, {"へ", 40.3, 40.5}, {"行く", 40.5, 40.8}},
			[]Word{{" 立ち", 20, 20.2}, {"は", 20.3, 20.5}, {"東", 39.7, 39.95}},
			" 私たち 立ちは東へ行く"},
		{"Chinese, the same at both sides", 20, 40,
			[]Word{{" 我", 19.6, 19.9}, {"们", 19.9, 19.98}, {"去", 20.1, 20.3}, {"很", 39.6, 39.9}, {"好", 40.05, 40.3}},
			[]Word{{" 们", 20, 20.1}, {"去", 20.1, 20.3}, {"很", 39.5, 39.7}, {"好", 39.8, 39.98}},
			" 我们 们去很好好"},
	} {
		tl, err := Compose(StyleFiles, []ManifestChapter{{Chapter: 1, FilePath: "a"}}, []AudioFile{{"a", 60}})
		if err != nil {
			t.Fatal(err)
		}
		words, patches := map[int][]Word{1: tc.words}, []Patch{{File: 0, Start: tc.start, End: tc.end, Words: tc.patch}}
		got := tl.BookWords(words, patches)
		if joined(got) != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, joined(got), tc.want)
		}
		for k, w := range got {
			if k > 0 && w.Start < got[k-1].Start || w.End < w.Start {
				t.Errorf("%s: %q at %g to %g after %g", tc.name, w.W, w.Start, w.End, got[max(k-1, 0)].Start)
			}
		}
		// The caller's words are its own: the stage lays the same ones twice.
		if again := tl.BookWords(words, patches); !reflect.DeepEqual(got, again) {
			t.Errorf("%s: a second time %q", tc.name, joined(again))
		}
	}
}

// A chapter's last word timed past its audio isn't cut by a window on the next chapter:
// the patch has only the next chapter's words.
func TestBookWordsWindowAtAChaptersStart(t *testing.T) {
	tl, err := Compose(StyleMarkers, []ManifestChapter{{Chapter: 1}, {Chapter: 2, Start: 10}}, []AudioFile{{"b.m4b", 60}})
	if err != nil {
		t.Fatal(err)
	}
	words := map[int][]Word{
		1: {{" the", 9.2, 9.4}, {" end", 9.5, 10.9}},
		2: {{" loop", 0.1, 0.5}, {" now", 6, 6.2}},
	}
	got := joined(tl.BookWords(words, []Patch{{File: 0, Start: 10, End: 15, Words: []Word{{" two", 10.1, 10.4}, {" days", 10.5, 10.8}}}}))
	if want := " the end two days now"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	// Nor is the next chapter's first word its half, when the window starts inside it.
	words[1][1].Start = 9.45
	got = joined(tl.BookWords(words, []Patch{{File: 0, Start: 9.6, End: 15, Words: []Word{{" two", 10.1, 10.4}, {" days", 10.5, 10.8}}}}))
	if want := " the end two days now"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	// Nor does the next chapter open with the last one's words heard again.
	words = map[int][]Word{1: {{" loop", 6, 6.5}, {" the", 9.2, 9.4}}, 2: {{" end", 0.1, 0.4}, {" comes", 0.5, 0.8}}}
	got = joined(tl.BookWords(words, []Patch{{File: 0, Start: 5, End: 10, Words: []Word{{" the", 9.2, 9.4}, {" end", 9.7, 9.9}}}}))
	if want := " the end end comes"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

// Two windows may be closer than a word: each patch heard one end of it. Where one goes
// on from the other (a long window in two) the first transcript has only the loop.
func TestBookWordsWindowsCloseTogether(t *testing.T) {
	tl, err := Compose(StyleFiles, []ManifestChapter{{Chapter: 1, FilePath: "a"}}, []AudioFile{{"a", 60}})
	if err != nil {
		t.Fatal(err)
	}
	words := map[int][]Word{1: {{" loop", 9, 9.5}, {" mar", 9.8, 10.1}, {"vel", 10.1, 10.3}, {"lous", 10.4, 10.7}, {" loop", 11, 11.5}, {" end", 21, 21.2}}}
	for _, tc := range []struct {
		name      string
		next      float64
		one, two  []Word
		wantWords string
	}{
		{"a word across both", 10.3, []Word{{" so", 9.2, 9.5}, {" Mars", 9.7, 10}}, []Word{{" loss", 10.3, 10.6}, {" he", 11, 11.2}}, " so marvellous he end"},
		{"the first has it whole", 10.3, []Word{{" so", 9.2, 9.5}, {" marvellous", 9.7, 10}}, []Word{{" loss", 10.3, 10.6}, {" he", 11, 11.2}}, " so marvellous he end"},
		{"the second has it whole", 10.3, []Word{{" so", 9.2, 9.5}, {" Mars", 9.7, 10}}, []Word{{" marvellous", 10.3, 10.6}, {" he", 11, 11.2}}, " so marvellous he end"},
		{"both have it whole", 10.3, []Word{{" so", 9.2, 9.5}, {" marvellous", 9.7, 10}}, []Word{{" marvellous", 10.3, 10.6}, {" he", 11, 11.2}}, " so marvellous he end"},
		{"one window in two", 10, []Word{{" so", 9.2, 9.5}, {" good", 9.7, 10}}, []Word{{" that", 10, 10.3}, {" he", 11, 11.2}}, " so good that he end"},
	} {
		patches := []Patch{{File: 0, Start: tc.next, End: 20, Words: tc.two}, {File: 0, Start: 5, End: 10, Words: tc.one}}
		if got := joined(tl.BookWords(words, patches)); got != tc.wantWords {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.wantWords)
		}
	}
	// A word both decodes have at the first window's end stays when the first transcript's
	// goes with the second, which may not have heard it.
	words = map[int][]Word{1: {{" went", 9.6, 9.95}, {" to", 10.1, 10.3}, {" loop", 10.4, 10.8}, {" end", 21, 21.2}}}
	got := joined(tl.BookWords(words, []Patch{
		{File: 0, Start: 5, End: 10, Words: []Word{{" he", 9, 9.2}, {" went", 9.5, 9.75}, {" to", 9.8, 9.98}}},
		{File: 0, Start: 10.05, End: 20, Words: []Word{{" the", 10.3, 10.5}, {" street", 10.5, 10.8}}},
	}))
	if want := " he went to the street end"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

// Two decodes that heard every word and time it alike, the patch only the words whole in
// its window and "ss" for a half: each word comes out once, wherever the window falls.
func TestBookWordsLosesNoWord(t *testing.T) {
	tl, err := Compose(StyleFiles, []ManifestChapter{{Chapter: 1, FilePath: "a"}}, []AudioFile{{"a", 60}})
	if err != nil {
		t.Fatal(err)
	}
	vocab := []string{"no", "never", "marvel|lous", "to", "the", "him", "twice", "don|'t", "twen|ty", "12|,|000", "Al|roy", "I"}
	for _, pieces := range []bool{true, false} {
		rnd := rand.New(rand.NewSource(1))
		for range 2000 {
			start := 5 + rnd.Float64()*5
			end := start + 4 + rnd.Float64()*10
			var said string
			var first, patch []Word
			var loop float64 // where the first transcript's loop goes on from
			for at := 0.0; at < 30; at += float64(rnd.Intn(2)) * 0.2 {
				parts := strings.Split(vocab[rnd.Intn(len(vocab))], "|")
				if !pieces {
					parts = []string{strings.Join(parts, "")}
				}
				parts[0] = " " + parts[0]
				var word []Word
				for _, w := range parts {
					to := at + 0.1 + rnd.Float64()*0.3
					word = append(word, Word{w, at, to})
					at = to
				}
				said += joined(word)
				from, to := word[0].Start, at
				switch {
				case from < start+0.5:
					first, loop = append(first, word...), to
				case to > end-0.5:
					for ; loop+0.3 < from; loop += 0.3 {
						first = append(first, Word{" loop", loop, loop + 0.3})
					}
					first, loop = append(first, word...), math.Inf(1)
				}
				if start <= from && to <= end {
					patch = append(patch, word...)
				} else if lo, hi := max(start, from), min(end, to); hi-lo > 0.05 {
					patch = append(patch, Word{" ss", lo, hi})
				}
			}
			got := tl.BookWords(map[int][]Word{1: first}, []Patch{{File: 0, Start: start, End: end, Words: patch}})
			got = slices.DeleteFunc(got, func(w Word) bool { return w.W == " ss" || w.W == " loop" })
			if joined(got) != said {
				t.Fatalf("pieces %v, window %g to %g:\n%q, want\n%q", pieces, start, end, joined(got), said)
			}
		}
	}
}

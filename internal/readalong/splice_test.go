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

// loop is the first transcript's looped words from..to, every 0.3 s.
func loop(from, to float64) []Word {
	var out []Word
	for at := from; at+0.3 <= to; at += 0.3 {
		out = append(out, Word{" loop", at, at + 0.3})
	}
	return out
}

// A heal's clip is decoded wider than its window (HealClip), so both decodes hear the
// words at the window's edges whole: they are stitched at a word both have at about one
// time, else each word goes by its middle. The window is 20 to 40 s; the first transcript
// has a loop inside it, the patch every word of its clip.
func TestBookWordsAtAWindowsEdges(t *testing.T) {
	for _, tc := range []struct {
		name         string
		before, past []Word // the first transcript's words before the loop (to 20.5) and after it (from 39.5)
		patch        []Word
		want         string
	}{
		{"a word both have at each edge",
			[]Word{{" nearly", 19.3, 19.7}, {" ten", 19.75, 19.98}, {" years", 20.1, 20.4}},
			[]Word{{" he", 39.6, 39.8}, {" said", 39.9, 40.3}, {" so", 40.4, 40.6}},
			[]Word{{" nearly", 19.2, 19.6}, {" ten", 19.7, 19.95}, {" years", 20, 20.4}, {" ago", 20.5, 20.9}, {" he", 39.5, 39.7}, {" said", 39.8, 40.2}, {" so", 40.3, 40.5}},
			" nearly ten years ago he said so"},
		{"a word the edge cuts, in pieces in the first transcript",
			[]Word{{" we", 19.3, 19.5}, {" were", 19.55, 19.75}, {" tro", 19.8, 20.1}, {"tting", 20.1, 20.4}},
			nil,
			[]Word{{" we", 19.2, 19.45}, {" were", 19.5, 19.7}, {" trotting", 19.75, 20.3}, {" down", 20.4, 20.6}},
			" we were trotting down"},
		{"timed apart, within half a second",
			[]Word{{" the", 19.4, 19.6}, {" street", 19.7, 20.2}},
			[]Word{{" she", 39.8, 40}, {" went", 40.1, 40.4}},
			[]Word{{" the", 19.0, 19.2}, {" street", 19.3, 19.8}, {" where", 20.2, 20.5}, {" she", 39.4, 39.6}, {" went", 39.7, 40}},
			" the street where she went"},
		// A first transcript that times its word at the edge far too long (19a-2's known
		// case: it cost the words after it).
		{"a word timed far too long",
			[]Word{{" grew", 19.2, 19.5}, {" dreadfully", 19.6, 23.9}},
			nil,
			[]Word{{" grew", 19.3, 19.55}, {" dreadfully", 19.6, 20.3}, {" white", 20.4, 20.7}, {" and", 20.8, 21}},
			" grew dreadfully white and"},
		// "no | no" with the loop right beside the first "no" (19a-2's known case: it came
		// out once).
		{"a word said again beside the loop",
			[]Word{{" said", 19.2, 19.4}, {" no", 19.5, 19.7}},
			nil,
			[]Word{{" said", 19.25, 19.45}, {" no", 19.5, 19.7}, {" no", 19.85, 20.1}, {" more", 20.2, 20.5}},
			" said no no more"},
		{"a word said again over the end",
			nil,
			[]Word{{" no", 39.8, 40.1}, {" more", 40.3, 40.5}},
			[]Word{{" said", 39.2, 39.4}, {" no", 39.5, 39.7}, {" no", 39.85, 40.1}, {" more", 40.3, 40.5}},
			" said no no more"},
		{"words said again in turn, the patch timed early",
			[]Word{{" twice", 19.0, 19.2}, {" marvellous", 19.3, 19.6}, {" no", 19.7, 19.9}, {" marvellous", 19.95, 20.4}},
			nil,
			[]Word{{" twice", 18.65, 18.85}, {" marvellous", 18.95, 19.3}, {" no", 19.35, 19.55}, {" marvellous", 19.6, 19.95}, {" no", 20, 20.2}, {" more", 20.3, 20.6}},
			" twice marvellous no marvellous no more"},
		{"a phrase said again",
			[]Word{{" went", 19.1, 19.3}, {" to", 19.35, 19.5}, {" him", 19.55, 19.8}},
			nil,
			[]Word{{" went", 18.5, 18.7}, {" to", 18.75, 18.9}, {" him", 18.95, 19.05}, {" went", 19.1, 19.3}, {" to", 19.35, 19.5}, {" him", 19.55, 19.8}, {" twice", 20, 20.4}},
			" went to him twice"},
		// No word both have: each word goes by its middle.
		{"nothing shared",
			[]Word{{" hands", 19.4, 19.8}, {" warmly", 19.85, 20.1}},
			[]Word{{" At", 40.1, 40.3}, {" Oxford", 40.4, 40.9}},
			[]Word{{" stands", 19.4, 19.8}, {" warm", 19.85, 20.05}, {" lee", 20.05, 20.3}, {" the", 39.2, 39.5}, {" sad", 39.8, 40.2}},
			" hands warmly lee the At Oxford"},
		{"the patch heard nothing near an edge",
			[]Word{{" the", 19.2, 19.4}, {" boulevard", 19.5, 20.3}, {" was", 20.3, 20.6}},
			nil,
			[]Word{{" in", 21.3, 21.6}, {" the", 21.6, 21.8}},
			" the boulevard in the"},
		// A dash joins words that are each spoken: one left after the patch's words
		// gets a space, never joined to them.
		{"a word a dash joined to one that went",
			nil,
			[]Word{{" said", 39.6, 39.9}, {"—", 39.9, 39.9}, {"he", 40.1, 40.2}, {"ard", 40.2, 40.4}, {" it", 40.5, 40.7}},
			[]Word{{" the", 39.2, 39.4}, {" preacher", 39.5, 39.95}},
			" the preacher heard it"},
		{"a word a dash joins to one that stays",
			nil,
			[]Word{{" twenty", 39.5, 39.9}, {"-", 40.1, 40.1}, {"five", 40.1, 40.4}, {" men", 40.5, 40.8}},
			[]Word{{" were", 39.2, 39.4}, {" ten", 39.5, 39.9}},
			" were ten-five men"},
		{"Japanese",
			[]Word{{" 私", 19.5, 19.8}, {"たち", 19.8, 20.3}},
			[]Word{{"へ", 40.3, 40.5}, {"行く", 40.5, 40.8}},
			[]Word{{" 私", 19.5, 19.8}, {"たち", 19.85, 20.3}, {"は", 20.3, 20.5}, {"東京", 39.7, 40.2}, {"へ", 40.3, 40.5}},
			" 私たちは東京へ行く"},
	} {
		tl, err := Compose(StyleFiles, []ManifestChapter{{Chapter: 1, FilePath: "a"}}, []AudioFile{{"a", 60}})
		if err != nil {
			t.Fatal(err)
		}
		first := slices.Concat(tc.before, loop(20.5, 39.5), tc.past)
		words, patches := map[int][]Word{1: first}, []Patch{{File: 0, Start: 20, End: 40, Words: tc.patch}}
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

// A chapter's last word timed past its audio is no word of the next chapter's window,
// and a clip that reaches back into the last chapter is stitched to it.
func TestBookWordsWindowAtAChaptersStart(t *testing.T) {
	tl, err := Compose(StyleMarkers, []ManifestChapter{{Chapter: 1}, {Chapter: 2, Start: 10}}, []AudioFile{{"b.m4b", 60}})
	if err != nil {
		t.Fatal(err)
	}
	words := map[int][]Word{
		1: {{" the", 9.2, 9.4}, {" end", 9.5, 10.9}},
		2: {{" loop", 0.1, 0.5}, {" now", 6, 6.2}},
	}
	for _, patch := range [][]Word{
		{{" two", 10.1, 10.4}, {" days", 10.5, 10.8}},
		{{" the", 9.2, 9.4}, {" end", 9.5, 9.9}, {" two", 10.1, 10.4}, {" days", 10.5, 10.8}},
	} {
		got := joined(tl.BookWords(words, []Patch{{File: 0, Start: 10, End: 15, Words: patch}}))
		if want := " the end two days now"; got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

// A long window in two: the second patch goes on from the first one's words, the first
// transcript having only the loop there.
func TestBookWordsWindowsCloseTogether(t *testing.T) {
	tl, err := Compose(StyleFiles, []ManifestChapter{{Chapter: 1, FilePath: "a"}}, []AudioFile{{"a", 60}})
	if err != nil {
		t.Fatal(err)
	}
	first := slices.Concat([]Word{{" so", 4, 4.3}}, loop(5.5, 19.5), []Word{{" end", 20.1, 20.4}})
	one := []Word{{" so", 4, 4.3}, {" good", 9.4, 9.7}, {" that", 9.8, 10.1}, {" he", 11, 11.2}}
	for _, tc := range []struct {
		name string
		two  []Word
	}{
		{"the second heard the first one's last words", []Word{{" good", 9.45, 9.7}, {" that", 9.8, 10.1}, {" he", 11, 11.2}, {" went", 19.6, 19.9}, {" end", 20.1, 20.4}}},
		{"the second heard none of them", []Word{{" he", 11, 11.2}, {" went", 19.6, 19.9}, {" end", 20.1, 20.4}}},
	} {
		patches := []Patch{{File: 0, Start: 10, End: 20, Words: tc.two}, {File: 0, Start: 5, End: 10, Words: one}}
		if got, want := joined(tl.BookWords(map[int][]Word{1: first}, patches)), " so good that he went end"; got != want {
			t.Errorf("%s: %q, want %q", tc.name, got, want)
		}
	}
}

// Two decodes that heard every word and time them up to 0.08 s apart, the patch every
// word whole in its clip (HealClipPad wider each side) and "ss" for a half at the clip's
// ends: each word comes out once, wherever the window falls.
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
			clipFrom, clipTo := start-HealClipPad, end+HealClipPad
			var said string
			var first, patch []Word
			var loopAt float64 // where the first transcript's loop goes on from
			shift := (rnd.Float64() - 0.5) * 0.1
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
					first, loopAt = append(first, word...), to
				case to > end-0.5:
					first = append(first, loop(loopAt, from)...)
					first, loopAt = append(first, word...), math.Inf(1)
				}
				if clipFrom <= from+shift && to+shift <= clipTo {
					for _, w := range word {
						jitter := (rnd.Float64() - 0.5) * 0.06
						patch = append(patch, Word{w.W, w.Start + shift + jitter, w.End + shift + jitter})
					}
				} else if lo, hi := max(clipFrom, from), min(clipTo, to); hi-lo > 0.05 {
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

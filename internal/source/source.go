// Package source holds Record, the normalized metadata of one importable
// audiobook (an Audible title), which matching and placement read.
package source

import (
	"regexp"
	"strconv"
	"strings"
)

// Record is normalized metadata for one importable audiobook file.
type Record struct {
	FileName   string // destination file name
	Title      string
	TitleShort string
	Author     string
	// Authors is every author credit (Author is the first); nil when the
	// source knows only one.
	Authors []string
	Series  string
	// SeriesPosition is the series position as the source spells it ("2.5",
	// "1-3"); Sequence is it parsed when it is one number.
	SeriesPosition string
	Narrator       string
	ASIN           string
	Year           string
	// ReleaseDate is the release day (YYYY-MM-DD) when the source gives a whole
	// date, else "" (a preorder's day is when it comes out).
	ReleaseDate string
	Sequence    float64
	HasSequence bool
	// RuntimeSec is the book's total length in seconds (0 = unknown). Fetch sources
	// that know it (Audible) populate it; it lets the stats sync tell an at-the-end
	// position from a mid-book one.
	RuntimeSec float64
	// UnavailableReason, when non-empty, says why this record can't be acquired
	// (e.g. an Audible periodical or a title without download rights). File-based
	// sources leave it empty; audible.import fails such a title with the reason
	// instead of asking for a license.
	UnavailableReason string
	// Preorder: the record is unavailable because it isn't released yet (its
	// UnavailableReason says so in words).
	Preorder bool
}

// decimalPosition is a series position written as a plain decimal number:
// ASCII digits, then at most one fraction.
var decimalPosition = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

// ParsePosition reads a single numeric series position from a listing or a
// record: a plain decimal ("3", "2.5", "0"), spaces around it ignored. Only
// that: strconv.ParseFloat's other spellings (a sign, an exponent, hex,
// underscores, NaN, Inf) are no series position a person writes, and NaN or
// Inf would compare as no number in matching and ordering (bridge#161).
func ParsePosition(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if !decimalPosition.MatchString(s) {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false // more digits than a float64 holds
	}
	return v, true
}

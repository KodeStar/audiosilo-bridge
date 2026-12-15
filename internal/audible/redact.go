package audible

import (
	"regexp"
	"slices"
	"strings"
)

// Redacted stands in for an account identifier RedactAccountIDs removed.
const Redacted = "[redacted]"

// redactedBare is Redacted inside brackets the text already has
// ("Customer id [redacted]").
const redactedBare = "redacted"

// Amazon's error text quotes the account it refused: a license denial reads
// "Customer id [A1B2C3D4E5F6G7] being throttled; ... does not has access to
// asin[B00H3R0B0W]". Every error the package builds from an Amazon answer
// (an HTTP error body, a license's denial reasons) passes through
// RedactAccountIDs before it exists as text, so no log line, job error, result,
// progress or anything sent to the server carries one. The ASIN and the human
// reason stay.
var (
	// A labelled customer id, directed id or device serial: the label stays,
	// its value goes ("Customer id [X]", "customer_id": "X", serial=X).
	labelledID = regexp.MustCompile(`(?i)\b((?:customer|directed|user|account)[ _-]?id|device[ _-]?serial(?:[ _-]?number)?|serial[ _-]?number)(\s*"?\s*[:=\[]\s*"?\s*)([^\[\]\s",;&}]+)`)
	// A token or secret after its label: quoted ("key": "value", key='value',
	// or a double quote a cut-off body never closed), right after the separator
	// (key=value, key:value), or after a space unless the value reads as a
	// title's words ("The Password: A Novel", titleWords; "password: hunter2"
	// goes). A label right after a path separator is a folder or a URL's path
	// ("/books/Password:Swordfish", ".../auth/token\": dial tcp"), never a key
	// (bridge#47).
	labelledSecret = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_/\\])((?:access|refresh|adp|session|id|auth)?[ _-]?token|password|cookie|private[ _-]?key)("?\s*[:=]\s*)("(?:[^"\\]|\\.)*"?|'[^']*'|[^\s"',;&}]+)`)
	// An Authorization header's value, whatever its shape: the scheme stays
	// (Bearer, Basic), the credential goes ("Authorization: Basic dXNlcjpwYXNz",
	// "authorization":"Bearer x", Go's map[Authorization:[Bearer x]]).
	authHeader = regexp.MustCompile(`(?i)\b(authorization"?\s*[:=]\s*\[?\s*"?\s*)(?:([A-Za-z][A-Za-z0-9-]*)\s+)?([^\s"',;&}\[\]]+)`)
	// Amazon's directed ids and account ids: amzn1.account.X, amzn1.actor.X,
	// amzn1.application-oa2-client.X.
	amazonID = regexp.MustCompile(`amzn1\.[A-Za-z0-9._-]+`)
	// Amazon's own tokens (access Atna|, refresh Atzr|, Atnr|, Atza|).
	amazonToken = regexp.MustCompile(`\bAt(?:na|nr|zr|za)\|[A-Za-z0-9._~+/=|-]+`)
	// A device's ADP token, whole: "{enc:...}{key:...}{iv:...}{name:...}{serial:...}"
	// (labelledSecret's value would stop at its first "}").
	adpToken = regexp.MustCompile(`\{enc:[^\s"]*`)
	// A bearer or basic credential with no Authorization label: any value but
	// a title's or a path's words (readsAsWords: "Bearer of Bad News", "Basic
	// Economics/Chapter One"), and never after a path separator, so a title
	// ("/books/Basic Economics/") keeps its words (bridge#47).
	bearer = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_/\\])(bearer|basic)(\s+)([A-Za-z0-9._~+/=-]+)`)
	// titleWord is one word of a title or a folder's name: letters only, an
	// optional capital then lower case, capitalized words joined by "-"
	// ("of", "Economics", "Economics-Second-Edition"); a credential's mixed
	// case, digits and symbols ("dXNlcjpw", "abc123", "sk-abc") never are.
	// fileTail is a file's name: no dot but its extension's ("Chapter01.mp3";
	// a JWT's two dots never are).
	titleWord = regexp.MustCompile(`^[A-Za-z][a-z]*(?:-[A-Z][a-z]*)*$`)
	fileTail  = regexp.MustCompile(`^[^./]+\.[A-Za-z][A-Za-z0-9]{0,3}$`)
	email     = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}`)
	// An unlabelled customer id: A then 10 or more capitals and digits, with a
	// digit (an all-capitals word like ACCESSDENIED is a reason, not an id).
	// ASINs start B0 or are 10 digits, so none matches.
	customerID = regexp.MustCompile(`\bA[0-9A-Z]{10,}\b`)
	// A device serial (32 hex, as the older profile's were) or a longer hex run.
	hexRun = regexp.MustCompile(`(?i)\b[0-9a-f]{32,}\b`)
	// A device serial as NewDeviceSerial makes them: 40 letters and digits.
	serial40 = regexp.MustCompile(`\b[A-Za-z0-9]{40}\b`)
)

// RedactAccountIDs removes Amazon account identifiers from s: customer ids
// (labelled or a bare A... id), amzn1.* directed and account ids, device
// serials (labelled, 32 or more hex, or 40 letters and digits), email
// addresses and tokens (an Authorization header's credential, a bearer or
// basic one, Amazon's Atna|/Atzr|, a labelled secret). ASINs (B0..., 10
// digits), the human-readable reason and the words of a title or path
// ("Basic Economics", "The Password: A Novel") are kept.
func RedactAccountIDs(s string) string {
	if s == "" {
		return s
	}
	s = amazonToken.ReplaceAllLiteralString(s, Redacted)
	s = adpToken.ReplaceAllLiteralString(s, Redacted)
	s = redactAuthorization(s)
	s = redactBearer(s)
	s = redactValues(labelledID, s)
	s = redactSecrets(s)
	s = amazonID.ReplaceAllLiteralString(s, Redacted)
	s = email.ReplaceAllLiteralString(s, Redacted)
	s = customerID.ReplaceAllStringFunc(s, func(m string) string {
		if strings.ContainsAny(m, "0123456789") {
			return Redacted
		}
		return m
	})
	s = hexRun.ReplaceAllLiteralString(s, Redacted)
	return serial40.ReplaceAllLiteralString(s, Redacted)
}

// minKnown is the shortest known value RedactKnown removes: anything shorter
// is no identifier (and would cut words apart).
const minKnown = 8

// RedactKnown is RedactAccountIDs that first removes each of known (an
// account's own customer id and device serial, values the caller holds)
// wherever it appears, whatever its shape.
func RedactKnown(s string, known ...string) string {
	for _, k := range known {
		if len(k) >= minKnown {
			s = strings.ReplaceAll(s, k, Redacted)
		}
	}
	return RedactAccountIDs(s)
}

// Redact returns err with its text redacted of the account's own identifiers
// (its customer id and device serial, by value) and every shape
// RedactAccountIDs knows; errors.Is and errors.As still see err.
func (c Credentials) Redact(err error) error {
	return redactedErr(err, c.CustomerID, c.DeviceSerial)
}

// redactValues replaces the value (the third group) of each of re's matches in
// s, keeping the label and separator. A value already redacted stays as it is,
// so redacting twice changes nothing.
func redactValues(re *regexp.Regexp, s string) string {
	return re.ReplaceAllStringFunc(s, func(m string) string {
		g := re.FindStringSubmatch(m)
		if isRedacted(g[3]) {
			return m
		}
		if strings.HasSuffix(strings.TrimSpace(g[2]), "[") {
			return g[1] + g[2] + redactedBare // "Customer id [redacted]"
		}
		return g[1] + g[2] + Redacted
	})
}

// readsAsWords reports whether v reads as the words of a title or a path
// rather than a credential: each "/"-separated part a titleWord (or empty),
// the last one a file's name too ("Economics", "Economics/Chapter",
// "Economics/Chapter01-Introduction.mp3"). A credential long enough to
// matter has a digit, a symbol or mixed case in some part.
func readsAsWords(v string) bool {
	parts := strings.Split(v, "/")
	for i, p := range parts {
		if p != "" && !titleWord.MatchString(p) && (i < len(parts)-1 || !fileTail.MatchString(p)) {
			return false
		}
	}
	return true
}

// titleWords reports whether a value after a label and a space reads as a
// title's words ("The Password: A Novel", "Token: Black"): readsAsWords,
// starting with a capital (a secret in prose, "password: hunter", doesn't).
func titleWords(v string) bool {
	return v != "" && v[0] >= 'A' && v[0] <= 'Z' && readsAsWords(v)
}

// isRedacted reports whether v is a value already redacted.
func isRedacted(v string) bool { return v == Redacted || v == redactedBare }

// authSchemes are the words an Authorization value may start with: one met
// alone is a scheme whose credential is already redacted, never a value.
var authSchemes = []string{"bearer", "basic", "digest", "negotiate", "token"}

// redactAuthorization removes an Authorization header's credential, keeping
// its scheme.
func redactAuthorization(s string) string {
	return authHeader.ReplaceAllStringFunc(s, func(m string) string {
		g := authHeader.FindStringSubmatch(m)
		label, scheme, value := g[1], g[2], g[3]
		if isRedacted(value) || scheme == "" && slices.Contains(authSchemes, strings.ToLower(value)) {
			return m
		}
		if scheme != "" {
			return label + scheme + " " + Redacted
		}
		return label + Redacted
	})
}

// redactBearer removes an unlabelled bearer or basic credential, keeping the
// word: any value but a title's or a path's words (readsAsWords).
func redactBearer(s string) string {
	return bearer.ReplaceAllStringFunc(s, func(m string) string {
		g := bearer.FindStringSubmatch(m)
		if readsAsWords(g[4]) {
			return m
		}
		return g[1] + g[2] + g[3] + Redacted
	})
}

// redactSecrets removes labelledSecret's values: a quoted one (its quotes
// kept; a double quote a cut-off body never closed takes the rest), one
// right after the separator, or one after a space unless it reads as a
// title's words ("The Password: A Novel", "Token: Black": titleWords).
func redactSecrets(s string) string {
	return labelledSecret.ReplaceAllStringFunc(s, func(m string) string {
		g := labelledSecret.FindStringSubmatch(m)
		head, sep, value := g[1]+g[2], g[3], g[4]
		if value[0] == '"' || value[0] == '\'' {
			q := value[:1]
			inner := value[1:]
			closed := strings.HasSuffix(inner, q)
			if closed {
				inner = inner[:len(inner)-1]
			}
			if inner == "" || isRedacted(inner) {
				return m
			}
			if closed {
				return head + sep + q + Redacted + q
			}
			return head + sep + q + Redacted
		}
		if isRedacted(value) || (strings.TrimRight(sep, " \t\r\n") != sep && titleWords(value)) {
			return m
		}
		return head + sep + Redacted
	})
}

// RedactedError is err with its text passed through RedactAccountIDs; errors.Is
// and errors.As still see err. Nil stays nil.
func RedactedError(err error) error { return redactedErr(err) }

// redactedErr is err redacted (RedactKnown with known); one already redacted
// gains known rather than a second wrapper.
func redactedErr(err error, known ...string) error {
	if err == nil {
		return nil
	}
	if r, ok := err.(*redactedError); ok { //nolint:errorlint // only err itself: a wrapper around one may add text
		if len(known) == 0 {
			return r
		}
		return &redactedError{err: r.err, known: append(slices.Clip(r.known), known...)}
	}
	return &redactedError{err: err, known: known}
}

type redactedError struct {
	err   error
	known []string
}

func (e *redactedError) Error() string { return RedactKnown(e.err.Error(), e.known...) }
func (e *redactedError) Unwrap() error { return e.err }

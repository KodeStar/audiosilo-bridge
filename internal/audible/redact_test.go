package audible

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// amazonRefusal is the shape of a real license refusal (edge jobs 594/595),
// with a made-up customer id.
const amazonRefusal = "Customer is not part of any plans; Customer id [A1B2C3D4E5F6G7] being throttled; " +
	"urn:cdo:AudibleApiExternalRouterService:Prod:Default[AAA], does not has access to asin[B00H3R0B0W]."

// Denied: every account identifier goes; the human reason and the ASIN stay.
func TestRedactAccountIDs(t *testing.T) {
	cases := []struct {
		name, in   string
		gone, kept []string
	}{
		{
			name: "license refusal",
			in:   amazonRefusal,
			gone: []string{"A1B2C3D4E5F6G7"},
			kept: []string{
				"Customer is not part of any plans", "Customer id [redacted] being throttled",
				"urn:cdo:AudibleApiExternalRouterService:Prod:Default[AAA]", "does not has access to asin[B00H3R0B0W].",
			},
		},
		{
			name: "amzn1 account id",
			in:   "no access for amzn1.account.AFAKEACCOUNTID123XYZ on B0HP4W2JK7",
			gone: []string{"amzn1.account", "AFAKEACCOUNTID123XYZ"},
			kept: []string{"no access for", "B0HP4W2JK7"},
		},
		{
			name: "directed id",
			in:   `{"directedId":"amzn1.actor.person.oid.A2FAKEFAKEFAKE"}`,
			gone: []string{"amzn1", "A2FAKEFAKEFAKE"},
		},
		{
			name: "labelled json customer id",
			in:   `{"customer_id": "A3XYZFAKE12345", "message": "throttled"}`,
			gone: []string{"A3XYZFAKE12345"},
			kept: []string{`"customer_id": "[redacted]"`, "throttled"},
		},
		{
			name: "email",
			in:   "account someone.name+audible@example.co.uk was refused",
			gone: []string{"someone.name", "example.co.uk"},
			kept: []string{"account [redacted] was refused"},
		},
		{
			name: "bearer",
			in:   "Authorization: Bearer Atna|EwICIFAKEtokenvalue.abc-123",
			gone: []string{"Atna|", "EwICIFAKEtokenvalue"},
			kept: []string{"Authorization:"},
		},
		{
			name: "amazon tokens and key=value",
			in:   `refresh Atzr|IwEBIFAKErefresh; access_token="sekrit-value"; adp_token: {enc:abc}`,
			gone: []string{"Atzr|", "IwEBIFAKErefresh", "sekrit-value", "enc:abc"},
			kept: []string{"refresh", "access_token="},
		},
		{
			name: "adp token, whole",
			in:   `x-adp-token: {enc:FAKEenc}{key:FAKEkey}{iv:FAKEiv}{name:FAKEname}{serial:Mg==} refused`,
			gone: []string{"FAKEenc", "FAKEkey", "FAKEiv", "FAKEname", "Mg=="},
			kept: []string{"x-adp-token: [redacted] refused"},
		},
		{
			name: "40-character serial",
			in:   "device aB3dE5gH7jK9mN1pQ3sT5vW7yZ9bC1dF3hJ5kL7n is throttled",
			gone: []string{"aB3dE5gH7jK9mN1pQ3sT5vW7yZ9bC1dF3hJ5kL7n"},
			kept: []string{"device [redacted] is throttled"},
		},
		{
			name: "device serial",
			in:   "device serial 0123456789ABCDEF0123456789ABCDEF is not registered; device_serial_number=FAKESERIAL1",
			gone: []string{"0123456789ABCDEF0123456789ABCDEF", "FAKESERIAL1"},
			kept: []string{"is not registered"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactAccountIDs(tc.in)
			for _, g := range tc.gone {
				if strings.Contains(got, g) {
					t.Errorf("%q survived: %s", g, got)
				}
			}
			for _, k := range tc.kept {
				if !strings.Contains(got, k) {
					t.Errorf("%q lost: %s", k, got)
				}
			}
			if again := RedactAccountIDs(got); again != got {
				t.Errorf("redacting twice changed it:\n%s\n%s", got, again)
			}
		})
	}
}

// Allowed: text with no account identifier is unchanged: ASINs (B0..., 10
// digits, an ISBN-10 ending X), all-capital reasons, paths and HTTP statuses.
func TestRedactAccountIDsKeepsASINs(t *testing.T) {
	for _, s := range []string{
		"does not has access to asin[B00H3R0B0W]",
		"no license voucher returned for B0HP4W2JK7",
		"the title 1774247545 isn't released yet",
		"the title 080442957X isn't released yet",
		"POST /1.0/content/B00H3R0B0W/licenserequest: HTTP 403: ACCESSDENIED ContentEligibility Ownership",
		"Customer is not part of any plans",
		"the token expired; sign in again",
		"",
	} {
		if got := RedactAccountIDs(s); got != s {
			t.Errorf("changed %q to %q", s, got)
		}
	}
}

// Denied: a license refusal never carries the customer id, whether Audible
// sends it as a denial reason or as an error body.
func TestLicenseErrorsRedactTheCustomerID(t *testing.T) {
	denial := fmt.Sprintf(`{"content_license":{"status_code":"Denied","license_denial_reasons":[{"message":%q,"rejectionReason":"ContentEligibility","validationType":"Ownership"}]}}`, amazonRefusal)
	for name, h := range map[string]http.HandlerFunc{
		"denial reason": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(denial)) },
		"error body": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"message":%q}`, amazonRefusal)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ts := httptest.NewServer(h)
			defer ts.Close()
			_, err := testClient(t, ts.URL).License(context.Background(), "B00H3R0B0W")
			if err == nil {
				t.Fatal("expected an error")
			}
			msg := err.Error()
			if strings.Contains(msg, "A1B2C3D4E5F6G7") {
				t.Fatalf("customer id in the error: %s", msg)
			}
			if !strings.Contains(msg, "B00H3R0B0W") || !strings.Contains(msg, "being throttled") {
				t.Fatalf("ASIN or reason lost: %s", msg)
			}
		})
	}
}

// Denied: a long error body cut for the message never leaves part of an id.
func TestSnippetRedactsBeforeCutting(t *testing.T) {
	body := strings.Repeat("x", 190) + " Customer id [A1B2C3D4E5F6G7]"
	if got := snippet([]byte(body)); strings.Contains(got, "A1B2") {
		t.Fatalf("part of the id survived the cut: %s", got)
	}
}

// RedactedError redacts the text and keeps errors.Is/As working.
func TestRedactedError(t *testing.T) {
	if RedactedError(nil) != nil {
		t.Fatal("nil must stay nil")
	}
	err := RedactedError(fmt.Errorf("asking Audible for a license: %w: %s", ErrNoRights, amazonRefusal))
	if strings.Contains(err.Error(), "A1B2C3D4E5F6G7") || !strings.Contains(err.Error(), "B00H3R0B0W") {
		t.Fatalf("not redacted: %s", err)
	}
	if !errors.Is(err, ErrNoRights) {
		t.Fatal("errors.Is lost the cause")
	}
	if RedactedError(err) != err {
		t.Fatal("wrapping twice")
	}
}

// Denied: the account's own customer id and serial go by value, whatever
// their shape (a short or odd one no pattern knows), and errors.Is still sees
// the cause; values too short to be an identifier are left alone.
func TestRedactKnown(t *testing.T) {
	const customer, serial = "Zq-odd.customer", "short-serial-9"
	in := "license for B00H3R0B0W denied: " + customer + " on " + serial + "; Customer id [A1B2C3D4E5F6G7]"
	got := RedactKnown(in, customer, serial, "abc", "")
	for _, gone := range []string{customer, serial, "A1B2C3D4E5F6G7"} {
		if strings.Contains(got, gone) {
			t.Fatalf("%q survived: %s", gone, got)
		}
	}
	if !strings.Contains(got, "B00H3R0B0W") || !strings.Contains(got, "denied") {
		t.Fatalf("the reason was lost: %s", got)
	}
	if RedactKnown("abc def", "abc") != "abc def" {
		t.Fatal("a value too short to be an identifier was removed")
	}

	creds := Credentials{CustomerID: customer, DeviceSerial: serial}
	err := creds.Redact(fmt.Errorf("%w: %s", ErrThrottled, in))
	if strings.Contains(err.Error(), customer) || strings.Contains(err.Error(), serial) || !errors.Is(err, ErrThrottled) {
		t.Fatalf("Credentials.Redact = %v", err)
	}
	// Redacting an already redacted error adds the values, no second wrapper.
	plain := RedactedError(errors.New(in))
	if again := creds.Redact(plain); strings.Contains(again.Error(), customer) || errors.Unwrap(again) != errors.Unwrap(plain) {
		t.Fatalf("redacting again = %v", again)
	}
	if creds.Redact(nil) != nil {
		t.Fatal("nil must stay nil")
	}
}

// Denied: a throttled license denial (the older profile) answers ErrThrottled
// and carries neither the customer id nor the device serial, even ones no
// pattern knows; the ASIN and the reason stay.
func TestLicenseThrottledRedactsTheAccount(t *testing.T) {
	const customer, serial = "Zq-odd.customer", "short-serial-9"
	denial := fmt.Sprintf(`{"content_license":{"status_code":"Denied","license_denial_reasons":[
		{"validationType":"Membership","rejectionReason":"RequesterEligibility","message":"Customer is not part of any plans"},
		{"validationType":"Ownership","rejectionReason":"CustomerThrottled","message":"Customer id [%s] being throttled on %s"}]}}`, customer, serial)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(denial)) }))
	defer ts.Close()
	cl := testClient(t, ts.URL)
	cl.creds.CustomerID, cl.creds.DeviceSerial = customer, serial
	_, err := cl.License(context.Background(), "B00H3R0B0W")
	if !errors.Is(err, ErrThrottled) {
		t.Fatalf("err = %v, want ErrThrottled", err)
	}
	if msg := err.Error(); strings.Contains(msg, customer) || strings.Contains(msg, serial) ||
		!strings.Contains(msg, "B00H3R0B0W") || !strings.Contains(msg, "being throttled") {
		t.Fatalf("err = %s", msg)
	}
}

// bridge#47: the credential shapes keep a title's or a path's words (allowed)
// and still remove every credential (denied), each redaction stable when run
// again.
func TestRedactCredentialShapes(t *testing.T) {
	kept := []string{
		"placing /books/Thomas Sowell/Basic Economics/Basic Economics.m4b: permission denied",
		"/books/Basic Economics/Chapter01-Introduction_Part.mp3: read-only file system",
		`installing "Basic Economics/Chapter01-Introduction.mp3": file exists`,
		"The Password: A Novel",
		"/books/The Password: A Novel/01.m4b",
		"Token Black",
		"/library/Token Black/Token Black.m4b",
		"Bearer of Bad News",
		"Basic Instinct: no space left on device",
		"the Authorization header was missing",
		"the token expired; sign in again",
		`installing "Basic Economics/Chapter One.mp3": file exists`,
		`installing "Basic Economics-Second-Edition": file exists`,
		"/books/Password:Swordfish/01.m4b",
		"/books/The Password: Book/01.m4b",
		`refreshing: Post "https://api.amazon.com/auth/token": dial tcp: i/o timeout`,
		"open /books/Token: Black/01.m4b: permission denied",
		"the cookie expired",
	}
	for _, s := range kept {
		if got := RedactAccountIDs(s); got != s {
			t.Errorf("changed %q to %q", s, got)
		}
	}
	removed := []struct{ in, want string }{
		{"Authorization: Basic dXNlcjpwYXNz", "Authorization: Basic [redacted]"},
		{"Authorization: Bearer short", "Authorization: Bearer [redacted]"},
		{`{"authorization":"Bearer sk-abc"}`, `{"authorization":"Bearer [redacted]"}`},
		{"header map[Authorization:[Bearer sk-abc] Accept:[*/*]]", "header map[Authorization:[Bearer [redacted]] Accept:[*/*]]"},
		{"authorization=opaque", "authorization=[redacted]"},
		{"sent Bearer abcdEFGH1234-ijkl.MNOP5678_qrstUVWX90 and failed", "sent Bearer [redacted] and failed"},
		{"Basic dXNlcjpwYXNzd29yZDEyMzQ1Njc4 refused", "Basic [redacted] refused"},
		{"password=x", "password=[redacted]"},
		{"password:hunter2", "password:[redacted]"},
		{`"password": "x"`, `"password": "[redacted]"`},
		{`{"password":"two words"}`, `{"password":"[redacted]"}`},
		{`password='two words' refused`, `password='[redacted]' refused`},
		{`"refresh_token": "has a \"quote\" inside"`, `"refresh_token": "[redacted]"`},
		{"token: eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2lnbmF0dXJl", "token: [redacted]"},
		{"session-token=abc; ubid=1", "session-token=[redacted]; ubid=1"},
		{"cookie=x-main", "cookie=[redacted]"},
		// Short secrets after a space, an unlabelled short credential, a
		// quoted value a cut-off body never closed.
		{"password: hunter2", "password: [redacted]"},
		{"password: hunter", "password: [redacted]"},
		{"access_token: abc123", "access_token: [redacted]"},
		{"Cookie: x-main=abc", "Cookie: [redacted]"},
		{"sent Bearer abc123 and failed", "sent Bearer [redacted] and failed"},
		{"Bearer sk-abc", "Bearer [redacted]"},
		{"Basic dXNlcjpwYXNz", "Basic [redacted]"},
		{"Authorization header: Bearer abc123", "Authorization header: Bearer [redacted]"},
		{`{"refresh_token":"abc`, `{"refresh_token":"[redacted]`},
		{`password: "two words cut`, `password: "[redacted]`},
		{"https://api.audible.com/x?access_token=abc&y=1", "https://api.audible.com/x?access_token=[redacted]&y=1"},
		// A secret that reads as a word: at the start, after prose, or a
		// lower-case bearer credential.
		{"Password: Swordfish", "Password: [redacted]"},
		{"error: Password: Swordfish refused", "error: Password: [redacted] refused"},
		{"x-amz-access-token: Abcdefghijk", "x-amz-access-token: [redacted]"},
		{"Bearer abcdefgh", "Bearer [redacted]"},
		{"sent bearer xyzabc and failed", "sent bearer [redacted] and failed"},
		// A compound key's last word is its label, in JSON and key=value.
		{`{"device_private_key": "-----BEGIN RSA PRIVATE KEY-----\nMIIE\n"}`, `{"device_private_key": "[redacted]"}`},
		{"device_private_key=MIIEvQIBADANBg", "device_private_key=[redacted]"},
		{`{"adp_token":"abc","csrf_token":"def"}`, `{"adp_token":"[redacted]","csrf_token":"[redacted]"}`},
		{"website_cookies=abc", "website_cookies=[redacted]"},
		{"store_authentication_cookie: abc", "store_authentication_cookie: [redacted]"},
		// A camelCase key's last word too.
		{`{"DevicePrivateKey":"MIIEvQIBADANBg"}`, `{"DevicePrivateKey":"[redacted]"}`},
		{`{"csrfToken":"abc","accessToken":"def"}`, `{"csrfToken":"[redacted]","accessToken":"[redacted]"}`},
		{`{"websiteCookies":[{"Name":"x-main","Value":"abc"}]}`, `{"websiteCookies":[redacted]}`},
		// A cookie label's structure goes whole (a cut-off one to the end),
		// and every pair of a Cookie or Set-Cookie header.
		{`{"website_cookies":[{"Name":"session-id","Value":"123-4567890"},{"Name":"x-main","Value":"abc"}],"store_authentication_cookie":{"cookie":"xyz"}}`,
			`{"website_cookies":[redacted],"store_authentication_cookie":[redacted]}`},
		{`{"website_cookies":[{"Name":"session-id","Value":"123-4`, `{"website_cookies":[redacted]`},
		{"header map[Accept:[*/*] Cookie:[session-id=123; x-main=abc]]", "header map[Accept:[*/*] Cookie:[redacted]]"},
		{"Cookie: session-id=123-456; x-main=abcd; at-main=secret", "Cookie: [redacted]; x-main=[redacted]; at-main=[redacted]"},
		{"Set-Cookie: x-main=abcdef; Domain=.amazon.com; Path=/; session-id=9", "Set-Cookie: [redacted]; Domain=.amazon.com; Path=/; session-id=[redacted]"},
		{"cookie=session-id=1; x-main=abc", "cookie=[redacted]; x-main=[redacted]"},
	}
	for _, tc := range removed {
		got := RedactAccountIDs(tc.in)
		if got != tc.want {
			t.Errorf("RedactAccountIDs(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if again := RedactAccountIDs(got); again != got {
			t.Errorf("redacting %q twice changed it to %q", got, again)
		}
	}
}

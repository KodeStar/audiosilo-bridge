package narration

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"strings"
)

// The package's fixed metadata: a modified date and a zip entry time that never
// change, so two builds of the same narration are the same bytes.
const (
	modified  = "2000-01-01T00:00:00Z"
	generator = "AudioSilo Bridge, from the narration"
	// dosDate1980 is 1980-01-01 in the zip format's MS-DOS date (time 00:00 is 0).
	dosDate1980 = 1<<5 | 1
)

const containerXML = `<?xml version="1.0" encoding="UTF-8"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
<rootfiles>
<rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>
</rootfiles>
</container>
`

const styleCSS = `body { margin: 0 5%; line-height: 1.5; }
h1 { font-size: 1.4em; margin: 1.5em 0 1em; }
p { margin: 0 0 0.8em; text-indent: 0; }
`

// sectionName is section k's file under OEBPS/ (k from 0).
func sectionName(k int) string { return fmt.Sprintf("text/c%04d.xhtml", k+1) }

// xmlEscaper escapes text for an XML text node or a double-quoted attribute.
var xmlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")

// esc escapes text for an XML text node or a double-quoted attribute.
func esc(s string) string { return xmlEscaper.Replace(s) }

// xhtmlHead opens an XHTML content document titled title.
func xhtmlHead(b *strings.Builder, lang, title, css string) {
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString("<!DOCTYPE html>\n")
	fmt.Fprintf(b, `<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops" lang="%s" xml:lang="%s">`+"\n", lang, lang)
	b.WriteString("<head>\n<meta charset=\"UTF-8\"/>\n")
	fmt.Fprintf(b, "<title>%s</title>\n", esc(title))
	if css != "" {
		fmt.Fprintf(b, "<link rel=\"stylesheet\" type=\"text/css\" href=\"%s\"/>\n", css)
	}
	b.WriteString("</head>\n")
}

// sentenceID is the id of the book's n-th sentence (from 1), headings not counted.
func sentenceID(n int) string { return fmt.Sprintf("as-%d", n) }

// sectionXHTML is one chapter's document: its title as the heading, then a p per
// paragraph, each on one line, its sentences each in a span with its id and one
// space between two. The ids are for an EPUB with Media Overlays, whose SMIL names
// an element (server#737): made from this file, it keeps the file's text, CFIs and
// places. The map and the readers still address by CFI, inside the spans.
func sectionXHTML(lang, title string, paras []paragraph) []byte {
	var b strings.Builder
	xhtmlHead(&b, lang, title, "../style.css")
	b.WriteString("<body>\n")
	fmt.Fprintf(&b, "<h1>%s</h1>\n", esc(title))
	for _, p := range paras {
		texts := make([]string, len(p))
		for k, s := range p {
			texts[k] = fmt.Sprintf(`<span id="%s">%s</span>`, s.ID, esc(s.Text))
		}
		fmt.Fprintf(&b, "<p>%s</p>\n", strings.Join(texts, " "))
	}
	b.WriteString("</body>\n</html>\n")
	return []byte(b.String())
}

// navXHTML is the table of contents.
func navXHTML(lang, title string, secs []section) []byte {
	var b strings.Builder
	xhtmlHead(&b, lang, title, "style.css")
	b.WriteString("<body>\n<nav epub:type=\"toc\" id=\"toc\">\n<h1>Contents</h1>\n<ol>\n")
	for k, s := range secs {
		fmt.Fprintf(&b, "<li><a href=\"%s\">%s</a></li>\n", sectionName(k), esc(s.title))
	}
	b.WriteString("</ol>\n</nav>\n</body>\n</html>\n")
	return []byte(b.String())
}

// packageOPF is the EPUB 3 package document; id is its dc:identifier.
func packageOPF(bk Book, lang, title, id string, sections int) []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	fmt.Fprintf(&b, `<package xmlns="http://www.idpf.org/2007/opf" version="3.0" unique-identifier="bookid" xml:lang="%s">`+"\n", lang)
	b.WriteString(`<metadata xmlns:dc="http://purl.org/dc/elements/1.1/">` + "\n")
	fmt.Fprintf(&b, "<dc:identifier id=\"bookid\">%s</dc:identifier>\n", id)
	fmt.Fprintf(&b, "<dc:title>%s</dc:title>\n", esc(title))
	fmt.Fprintf(&b, "<dc:language>%s</dc:language>\n", lang)
	for _, a := range bk.Authors {
		if a = clean(a); a != "" {
			fmt.Fprintf(&b, "<dc:creator>%s</dc:creator>\n", esc(a))
		}
	}
	for _, n := range bk.Narrators {
		if n = clean(n); n != "" {
			fmt.Fprintf(&b, "<dc:contributor>%s</dc:contributor>\n", esc(n))
		}
	}
	fmt.Fprintf(&b, "<meta property=\"dcterms:modified\">%s</meta>\n", modified)
	fmt.Fprintf(&b, "<meta name=\"generator\" content=\"%s\"/>\n", generator)
	b.WriteString("</metadata>\n<manifest>\n")
	b.WriteString(`<item id="nav" href="nav.xhtml" media-type="application/xhtml+xml" properties="nav"/>` + "\n")
	b.WriteString(`<item id="css" href="style.css" media-type="text/css"/>` + "\n")
	for k := range sections {
		fmt.Fprintf(&b, "<item id=\"c%04d\" href=\"%s\" media-type=\"application/xhtml+xml\"/>\n", k+1, sectionName(k))
	}
	b.WriteString("</manifest>\n<spine>\n")
	for k := range sections {
		fmt.Fprintf(&b, "<itemref idref=\"c%04d\"/>\n", k+1)
	}
	b.WriteString("</spine>\n</package>\n")
	return []byte(b.String())
}

// identifier is the book's dc:identifier: from the sections' bodies, so the same
// narration is the same book.
func identifier(bodies [][]byte) string {
	h := sha256.New()
	for _, body := range bodies {
		_, _ = h.Write(body)
	}
	return "urn:audiosilo:narration:" + hex.EncodeToString(h.Sum(nil))[:32]
}

// pack writes the EPUB: every entry stored, mimetype first, in a fixed order, with
// fixed times and no extra fields or data descriptors.
func pack(bk Book, secs []section, bodies [][]byte) ([]byte, error) {
	lang := language(bk.Language)
	title := bookTitle(bk)
	type entry struct {
		name string
		data []byte
	}
	entries := []entry{
		{"mimetype", []byte("application/epub+zip")},
		{"META-INF/container.xml", []byte(containerXML)},
		{"OEBPS/content.opf", packageOPF(bk, lang, title, identifier(bodies), len(secs))},
		{"OEBPS/nav.xhtml", navXHTML(lang, title, secs)},
		{"OEBPS/style.css", []byte(styleCSS)},
	}
	for k, body := range bodies {
		entries = append(entries, entry{"OEBPS/" + sectionName(k), body})
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		fh := &zip.FileHeader{
			Name:               e.name,
			Method:             zip.Store,
			CRC32:              crc32.ChecksumIEEE(e.data),
			CompressedSize64:   uint64(len(e.data)),
			UncompressedSize64: uint64(len(e.data)),
			ModifiedDate:       dosDate1980,
			ReaderVersion:      20,
			CreatorVersion:     20,
		}
		fh.SetMode(0o644)
		w, err := zw.CreateRaw(fh)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(e.data); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

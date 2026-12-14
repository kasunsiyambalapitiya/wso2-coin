// Copyright (c) 2026 WSO2 LLC. (https://www.wso2.com).
//
// WSO2 LLC. licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package evidence

import (
	"bytes"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

var (
	pdfBytes  = append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte{0x11}, 64)...)
	jpegBytes = append([]byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00"), bytes.Repeat([]byte{0x11}, 64)...)
	pngBytes  = append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), bytes.Repeat([]byte{0x22}, 64)...)
)

func TestSniffType(t *testing.T) {
	for name, tc := range map[string]struct {
		body             []byte
		ext, contentType string
	}{
		"pdf":  {pdfBytes, "pdf", "application/pdf"},
		"jpeg": {jpegBytes, "jpg", "image/jpeg"},
		"png":  {pngBytes, "png", "image/png"},
	} {
		ext, ct, ok := SniffType(tc.body)
		if !ok || ext != tc.ext || ct != tc.contentType {
			t.Errorf("%s = %q %q %v, want %q %q", name, ext, ct, ok, tc.ext, tc.contentType)
		}
	}
	for name, b := range map[string][]byte{
		"empty": nil,
		"gif":   []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00"),
		"webp":  []byte("RIFF\x40\x00\x00\x00WEBPVP8 "),
		"heic":  []byte("\x00\x00\x00\x18ftypheic\x00\x00\x00\x00mif1heic"),
		"svg":   []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		"html":  []byte("<html><body>hi</body></html>"),
		"text":  []byte("just some text"),
		"zip":   []byte("PK\x03\x04\x14\x00\x00\x00"),
		// The magic number must open the file: a PDF header after other bytes is not a PDF.
		"pdf after text": append([]byte("hello "), pdfBytes...),
	} {
		if ext, ct, ok := SniffType(b); ok {
			t.Errorf("%s accepted as %q %q", name, ext, ct)
		}
	}
}

func TestCleanFileName(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"plain":                {"receipt.pdf", "receipt.pdf"},
		"spaces kept inside":   {"Q1 receipt (final).pdf", "Q1 receipt (final).pdf"},
		"windows path":         {`C:\Users\me\Desktop\receipt.pdf`, "receipt.pdf"},
		"unix path":            {"/home/me/receipt.pdf", "receipt.pdf"},
		"traversal":            {"../../etc/passwd", "passwd"},
		"mixed separators":     {`a/b\c/d.png`, "d.png"},
		"trailing separator":   {"dir/", "dir"},
		"empty":                {"", "file"},
		"blank":                {"  \t ", "file"},
		"dot":                  {".", "file"},
		"dots":                 {"..", "file"},
		"only a slash":         {"/", "file"},
		"only controls":        {"\x00\x01\x1f", "file"},
		"nul and tab":          {"re\x00ce\tipt.pdf", "receipt.pdf"},
		"newlines":             {"a\r\nContent-Type: text/html\r\n.pdf", "html.pdf"},
		"C1 control":           {"bell\u0085.png", "bell.png"},
		"delete":               {"a\x7fb.png", "ab.png"},
		"bidi override":        {"invoice\u202Efdp.exe", "invoicefdp.exe"},
		"bidi isolate":         {"a\u2066b\u2069.pdf", "ab.pdf"},
		"invalid utf-8":        {"a\xffb\xfe.pdf", "ab.pdf"},
		"sinhala":              {"රිසිට්පත.pdf", "රිසිට්පත.pdf"},
		"zero width joiner":    {"ශ්\u200dරී.pdf", "ශ්\u200dරී.pdf"}, // legitimate in Sinhala and emoji
		"emoji":                {"party 🎉.png", "party 🎉.png"},
		"trimmed":              {"  receipt.pdf  ", "receipt.pdf"},
		"path with a dot name": {"x/..", "file"},
	} {
		if got := CleanFileName(tc.in); got != tc.want {
			t.Errorf("%s: CleanFileName(%q) = %q, want %q", name, tc.in, got, tc.want)
		}
	}

	// Cut to 120 characters, never inside a character, and still valid UTF-8.
	long := strings.Repeat("a", 119) + ".pdf"
	if got := CleanFileName(long); utf8.RuneCountInString(got) != 120 || got != long[:120] {
		t.Errorf("long name = %d runes %q", utf8.RuneCountInString(got), got)
	}
	exact := strings.Repeat("b", 120)
	if got := CleanFileName(exact); got != exact {
		t.Errorf("a 120-character name changed: %d runes", utf8.RuneCountInString(got))
	}
	for _, glyph := range []string{"අ", "த", "🎉"} {
		got := CleanFileName(strings.Repeat(glyph, 300))
		if n := utf8.RuneCountInString(got); n != 120 || !utf8.ValidString(got) || got != strings.Repeat(glyph, 120) {
			t.Errorf("300 x %q = %d runes, valid %v", glyph, n, utf8.ValidString(got))
		}
	}
	// The cut must not leave a trailing space, and a name that is blank after it is "file".
	if got := CleanFileName(strings.Repeat("c", 119) + " d"); got != strings.Repeat("c", 119) {
		t.Errorf("trailing space kept: %q", got)
	}
}

func TestBlobPath(t *testing.T) {
	const id = "0192f3c4-7d1e-7a40-9b2c-5e8f1a2b3c4d"
	const install = "6ccd780c-baba-1026-9564-5b8c656024db"                      // MySQL's UUID(): lower-case, with dashes
	at := time.Date(2027, 3, 31, 22, 0, 0, 0, time.FixedZone("UTC-5", -5*3600)) // 2027-04-01 03:00 UTC
	if got := BlobPath(install, id, "pdf", at); got != "claims/"+install+"/2027/04/"+id+".pdf" {
		t.Fatalf("path = %q", got)
	}
	if got := Prefix(install); got != "claims/"+install+"/" || !strings.HasPrefix(BlobPath(install, id, "pdf", at), got) {
		t.Fatalf("prefix = %q", got)
	}
	if !ValidPath(BlobPath(install, id, "jpg", at)) || !ValidPath(BlobPath(install, id, "png", at)) {
		t.Fatal("a path BlobPath builds is not valid")
	}
	// Another database's install id is still an evidence path (it can be signed); the sweep checks the prefix.
	if !ValidPath(BlobPath("0192f3c4-0000-7000-8000-000000000001", id, "pdf", at)) {
		t.Fatal("another install id's path is not valid")
	}
	in := "claims/" + install + "/"
	for _, bad := range []string{
		"", in + "2027/03/" + id, in + "2027/03/" + id + ".gif", in + "2027/03/" + id + ".pdf?a=b",
		in + "2027/3/" + id + ".pdf", in + "2027/03/../" + id + ".pdf", "products/" + install + "/2027/03/" + id + ".pdf",
		in + "2027/03/not-a-uuid.pdf", "/" + in + "2027/03/" + id + ".pdf", in + "2027/03/" + id + ".pdf\n",
		in + "2027/03/" + strings.ToUpper(id) + ".pdf",
		"claims/2027/03/" + id + ".pdf", // no install id: the shape before it
		"claims/" + strings.ToUpper(install) + "/2027/03/" + id + ".pdf",
		"claims/not-an-install-id/2027/03/" + id + ".pdf",
		"claims/" + install + "/x/2027/03/" + id + ".pdf",
	} {
		if ValidPath(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestValidInstallID(t *testing.T) {
	if !ValidInstallID("6ccd780c-baba-1026-9564-5b8c656024db") {
		t.Fatal("a MySQL UUID() was refused")
	}
	for _, bad := range []string{"", "6CCD780C-BABA-1026-9564-5B8C656024DB", "6ccd780cbaba102695645b8c656024db",
		"6ccd780c-baba-1026-9564-5b8c656024db/", "../6ccd780c-baba-1026-9564-5b8c656024d", " 6ccd780c-baba-1026-9564-5b8c656024db"} {
		if ValidInstallID(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

// TM-21: a file is saved under the extension of the type its bytes are, whatever its name says.
func TestDownloadName(t *testing.T) {
	for name, tc := range map[string]struct{ in, ext, want string }{
		"matches":         {"receipt.pdf", "pdf", "receipt.pdf"},
		"upper case":      {"Scan.PNG", "png", "Scan.PNG"},
		"jpeg is jpg":     {"photo.jpeg", "jpg", "photo.jpeg"},
		"JPEG is jpg":     {"photo.JPEG", "jpg", "photo.JPEG"},
		"hta":             {"claim.hta", "pdf", "claim.hta.pdf"},
		"exe":             {"setup.exe", "png", "setup.exe.png"},
		"no extension":    {"receipt", "pdf", "receipt.pdf"},
		"other image":     {"photo.jpg", "png", "photo.jpg.png"},
		"jpeg is not png": {"photo.jpeg", "png", "photo.jpeg.png"},
		"pdf in middle":   {"a.pdf.hta", "pdf", "a.pdf.hta.pdf"},
		"no dot":          {"pdf", "pdf", "pdf.pdf"},
		"trailing dot":    {"claim.hta.", "pdf", "claim.hta..pdf"},
		"kelvin sign":     {"a.jpgK", "jpg", "a.jpgK.jpg"},
		"fallback name":   {"file", "jpg", "file.jpg"},
		"long name":       {strings.Repeat("අ", 120), "pdf", strings.Repeat("අ", 120) + ".pdf"},
		"unknown ext":     {"claim.hta", "hta", "claim.hta"},
		"no ext":          {"claim.hta", "", "claim.hta"},
	} {
		if got := DownloadName(tc.in, tc.ext); got != tc.want {
			t.Errorf("%s: DownloadName(%q, %q) = %q, want %q", name, tc.in, tc.ext, got, tc.want)
		}
	}
	for p, want := range map[string]string{testPath: "pdf", "a/b.jpg": "jpg", "a/b.png": "png", "a/b.hta": "", "a/b": "", "a/b.PDF": ""} {
		if got := extOf(p); got != want {
			t.Errorf("extOf(%q) = %q, want %q", p, got, want)
		}
	}
}

func TestContentDisposition(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"ascii":    {"receipt.pdf", `attachment; filename="receipt.pdf"`},
		"spaces":   {"Q1 receipt.pdf", `attachment; filename="Q1 receipt.pdf"`},
		"quote":    {`say "hi".pdf`, `attachment; filename="say _hi_.pdf"; filename*=UTF-8''say%20%22hi%22.pdf`},
		"slash":    {`a\b.pdf`, `attachment; filename="a_b.pdf"; filename*=UTF-8''a%5Cb.pdf`},
		"semi":     {"a;b.pdf", `attachment; filename="a;b.pdf"`},
		"emoji":    {"🎉.png", `attachment; filename="_.png"; filename*=UTF-8''%F0%9F%8E%89.png`},
		"percent":  {"100%.pdf", `attachment; filename="100%.pdf"`},
		"asterisk": {"a*b'c.pdf", `attachment; filename="a*b'c.pdf"`},
		"reserved": {"é*'(1)~.pdf", `attachment; filename="_*'(1)~.pdf"; filename*=UTF-8''%C3%A9%2A%27%281%29~.pdf`},
	} {
		if got := contentDisposition(tc.in); got != tc.want {
			t.Errorf("%s: contentDisposition(%q) = %q, want %q", name, tc.in, got, tc.want)
		}
	}
	// Sinhala: one "_" per character in the plain name, the whole name percent-encoded after it.
	if got := contentDisposition("අ.pdf"); got != `attachment; filename="_.pdf"; filename*=UTF-8''%E0%B6%85.pdf` {
		t.Errorf("sinhala = %q", got)
	}
	// Whatever the name, the header is one line of printable ASCII.
	for _, name := range []string{"a\r\nb", "\x00", "ශ්‍රී", "x\u202Ey", strings.Repeat("අ", 120)} {
		got := contentDisposition(CleanFileName(name))
		for _, r := range got {
			if r < 0x20 || r > 0x7e {
				t.Errorf("contentDisposition(%q) holds %U: %q", name, r, got)
				break
			}
		}
	}
}

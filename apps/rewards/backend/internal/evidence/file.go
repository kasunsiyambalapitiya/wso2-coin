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
	"fmt"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// MaxUnattached is how many uploads one user may hold that no claim has taken yet (backend-spec §8.4).
const MaxUnattached = 10

// maxNameRunes is the longest file name kept, in characters.
const maxNameRunes = 120

// contentTypes are the types evidence may be (PDF, JPEG and PNG), by the blob extension each is stored under. It
// is the only list: SniffType accepts exactly these, and the blob's content type, the read link's and the download
// name's extension all come from it, so a type added here is added everywhere at once.
var contentTypes = map[string]string{"pdf": "application/pdf", "jpg": "image/jpeg", "png": "image/png"}

// SniffType decides what a file is from its first bytes alone: the part's own content type and file name are
// not trusted. It accepts the types in contentTypes and returns the blob extension and the content type to store.
func SniffType(b []byte) (ext, contentType string, ok bool) {
	ct := http.DetectContentType(b)
	for ext, t := range contentTypes {
		if t == ct {
			return ext, ct, true
		}
	}
	return "", "", false
}

// CleanFileName is the name shown back to people: the base name only (a browser may send a whole path, with
// either kind of separator), without control characters or bidirectional overrides, valid UTF-8, at most 120
// characters, and "file" when nothing is left. It is shown as text, and a download is saved under its
// DownloadName; it never becomes part of a blob path.
func CleanFileName(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || isBidiOverride(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(name, ""))
	name = strings.TrimSpace(path.Base(strings.ReplaceAll(name, "\\", "/")))
	if utf8.RuneCountInString(name) > maxNameRunes {
		name = string([]rune(name)[:maxNameRunes])
		name = strings.TrimSpace(name)
	}
	switch name {
	case "", ".", "..", "/":
		return "file"
	}
	return name
}

// extOf is the blob extension of an evidence path ("pdf", "jpg" or "png"), and "" for any other path.
func extOf(p string) string {
	ext := strings.TrimPrefix(path.Ext(p), ".")
	if _, ok := contentTypes[ext]; !ok {
		return ""
	}
	return ext
}

// DownloadName is the name a file is saved under when it is downloaded: the name the claimant gave it, with the
// extension of the type its bytes were found to be (ext, as SniffType gives it) appended unless the name already
// ends with that extension. A PDF named claim.hta downloads as claim.hta.pdf, so a file is never saved under an
// extension that would open it as something it is not. The extension's case does not matter, and .jpeg counts as
// jpg. An ext that is not one of SniffType's changes nothing. The name shown in a claim stays the one given.
func DownloadName(fileName, ext string) string {
	if _, ok := contentTypes[ext]; !ok || hasExt(fileName, ext) || (ext == "jpg" && hasExt(fileName, "jpeg")) {
		return fileName
	}
	return fileName + "." + ext
}

// hasExt reports whether name ends with a dot and ext, in any case. ext is ASCII, and so the tail it is compared
// with must be: a look-alike letter (U+212A, the Kelvin sign, folds to k) is longer than one byte and never
// matches. No accepted extension has a k today; the test case for it guards a type added later.
func hasExt(name, ext string) bool {
	suffix := "." + ext
	return len(name) >= len(suffix) && strings.EqualFold(name[len(name)-len(suffix):], suffix)
}

// isBidiOverride is U+202A to U+202E and U+2066 to U+2069: the marks that make a name read backwards or
// hide its real ending. The joiners that Sinhala and emoji need are not among them.
func isBidiOverride(r rune) bool {
	return (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069)
}

// uuidRe is a lower-case UUID with dashes: an upload id, and an install id (MySQL's UUID()).
const uuidRe = `[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`

var (
	pathRe    = regexp.MustCompile(`^claims/` + uuidRe + `/[0-9]{4}/[0-9]{2}/` + uuidRe + `\.(pdf|jpg|png)$`)
	installRe = regexp.MustCompile(`^` + uuidRe + `$`)
)

// ValidInstallID reports whether id can be an install id: a lower-case UUID, as the migration's UUID() makes it.
func ValidInstallID(id string) bool { return installRe.MatchString(id) }

// Prefix is the part of the container that belongs to one database: claims/{installId}/. Every upload of that
// database lives under it, and the cleanup job's sweep lists and deletes nothing else, so two databases that
// share a container never touch each other's files.
func Prefix(installID string) string { return "claims/" + installID + "/" }

// BlobPath is where an upload lives: claims/{installId}/{yyyy}/{mm}/{uploadId}.{ext}, with the month in UTC.
func BlobPath(installID, uploadID, ext string, now time.Time) string {
	now = now.UTC()
	return fmt.Sprintf("%s%04d/%02d/%s.%s", Prefix(installID), now.Year(), int(now.Month()), uploadID, ext)
}

// ValidPath reports whether p has the shape BlobPath builds, for any install id. Nothing else is ever signed.
// The sweep also checks that p is under its own Prefix.
func ValidPath(p string) bool { return pathRe.MatchString(p) }

// contentDisposition is the header both Put and the read SAS carry: a download, never shown inline. The plain
// filename is printable ASCII (anything else becomes "_"), and a name that needed changing also goes out as
// filename* (RFC 6266) so browsers show the real one.
func contentDisposition(fileName string) string {
	var plain strings.Builder
	for _, r := range fileName {
		if r < 0x20 || r > 0x7e || r == '"' || r == '\\' {
			plain.WriteByte('_')
		} else {
			plain.WriteRune(r)
		}
	}
	v := `attachment; filename="` + plain.String() + `"`
	if plain.String() == fileName {
		return v
	}
	return v + "; filename*=UTF-8''" + percentEncode(fileName)
}

// percentEncode escapes everything outside RFC 5987's attr-char set.
func percentEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("!#$&+-.^_`|~", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

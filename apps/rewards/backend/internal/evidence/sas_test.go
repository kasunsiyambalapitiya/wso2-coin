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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/sas"
)

// azuriteKey is the storage emulator's published development key.
const azuriteKey = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw=="

func newSharedKeyClient(t *testing.T, accountURL, container string) *Client {
	t.Helper()
	c, err := New(Config{AccountURL: accountURL, Container: container, AccountKey: azuriteKey})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func parsedQuery(t *testing.T, raw string) url.Values {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}

func assertEq(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func at(s string) func() time.Time {
	tm, _ := time.Parse(time.RFC3339, s)
	return func() time.Time { return tm }
}

func TestEvidenceReadSAS(t *testing.T) {
	c := newSharedKeyClient(t, "http://127.0.0.1:10000/devstoreaccount1", testContainer)
	c.now = at("2027-03-10T10:00:30Z")
	u := *c.ReadURL(context.Background(), testPath, "Q1 receipt.pdf", 15*time.Minute)
	if !strings.HasPrefix(u, "http://127.0.0.1:10000/devstoreaccount1/"+testContainer+"/"+testPath+"?") {
		t.Fatalf("url = %s", u)
	}
	q := parsedQuery(t, u)
	assertEq(t, q.Get("sr"), "b") // this blob only
	assertEq(t, q.Get("sp"), "r") // read, nothing else
	assertEq(t, q.Get("spr"), "https,http")
	assertEq(t, q.Get("se"), "2027-03-10T10:15:30Z") // 15 minutes from now
	assertEq(t, q.Get("st"), "2027-03-10T09:55:30Z") // a little before, for clock skew
	assertEq(t, q.Get("rscd"), `attachment; filename="Q1 receipt.pdf"`)
	assertEq(t, q.Get("rsct"), "application/pdf") // the sniffed type, from the path
	if q.Get("sig") == "" {
		t.Fatal("no signature")
	}

	// The expiry follows the clock and the ttl, with no per-day sharing: evidence URLs are never cached.
	c.now = at("2027-03-10T10:05:00Z")
	next := *c.ReadURL(context.Background(), testPath, "Q1 receipt.pdf", 15*time.Minute)
	assertEq(t, parsedQuery(t, next).Get("se"), "2027-03-10T10:20:00Z")
	if next == u {
		t.Fatal("two URLs five minutes apart are the same")
	}
	assertEq(t, parsedQuery(t, *c.ReadURL(context.Background(), testPath, "a.pdf", 5*time.Minute)).Get("se"), "2027-03-10T10:10:00Z")

	// One URL reads one blob: another path gets another signature.
	other := "claims/" + testInstall + "/2027/03/0192f3c4-7d1e-7a40-9b2c-5e8f1a2b3c4e.png"
	if parsedQuery(t, *c.ReadURL(context.Background(), other, "Q1 receipt.pdf", ReadTTL)).Get("sig") == parsedQuery(t, next).Get("sig") {
		t.Fatal("two blobs share a signature")
	}
	// A different file name is a different rscd and so a different signature.
	if parsedQuery(t, *c.ReadURL(context.Background(), testPath, "other.pdf", ReadTTL)).Get("sig") == parsedQuery(t, next).Get("sig") {
		t.Fatal("the signature does not cover the file name")
	}

	// TM-21: the download is saved under the sniffed type's extension, from the path, so a stored PDF named
	// claim.hta downloads as claim.hta.pdf, and a PNG named as a PDF as a PNG.
	q = parsedQuery(t, *c.ReadURL(context.Background(), testPath, "claim.hta", ReadTTL))
	assertEq(t, q.Get("rscd"), `attachment; filename="claim.hta.pdf"`)
	assertEq(t, q.Get("rsct"), "application/pdf")
	q = parsedQuery(t, *c.ReadURL(context.Background(), other, "Q1 receipt.pdf", ReadTTL))
	assertEq(t, q.Get("rscd"), `attachment; filename="Q1 receipt.pdf.png"`)
	assertEq(t, q.Get("rsct"), "image/png")

	// A name that is not plain ASCII goes into rscd as the header Put stores.
	rscd := parsedQuery(t, *c.ReadURL(context.Background(), testPath, "රිසිට්.pdf", ReadTTL)).Get("rscd")
	assertEq(t, rscd, contentDisposition("රිසිට්.pdf"))
	if !strings.HasPrefix(rscd, "attachment;") {
		t.Fatalf("rscd = %q", rscd)
	}

	for _, bad := range []string{"claims/" + testInstall + "/2027/03/../" + testID + ".pdf", "", testPath + "?a=b",
		"products/" + testID + "/front-3f9a2c1d.jpg", "claims/2027/03/" + testID + ".pdf"} {
		if c.ReadURL(context.Background(), bad, "a.pdf", ReadTTL) != nil {
			t.Errorf("signed %q", bad)
		}
	}
}

func TestEvidenceReadSASHTTPSOnlyOffLoopback(t *testing.T) {
	c := newSharedKeyClient(t, "https://acc.blob.core.windows.net", "rewards-evidence")
	c.now = at("2027-03-10T10:00:00Z")
	u := *c.ReadURL(context.Background(), testPath, "a.pdf", ReadTTL)
	if !strings.HasPrefix(u, "https://acc.blob.core.windows.net/rewards-evidence/"+testPath+"?") {
		t.Fatalf("url = %s", u)
	}
	assertEq(t, parsedQuery(t, u).Get("spr"), "https")
}

func TestDisabledClient(t *testing.T) {
	d := Disabled()
	if d.ReadURL(context.Background(), testPath, "a.pdf", ReadTTL) != nil {
		t.Fatal("disabled client signed a URL")
	}
	if err := d.Put(context.Background(), testPath, []byte{1}, "a.pdf"); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("put = %v", err)
	}
	assertEq(t, d.Health(), HealthNotConfigured)
	d.Start(context.Background()) // no-op, must not panic
}

func TestDelegationKeyRenewal(t *testing.T) {
	signer := newSharedKeyClient(t, "https://acc.blob.core.windows.net", testContainer).sign
	var calls []struct{ start, expiry time.Time }
	fail := false
	c := &Client{accountURL: "https://acc.blob.core.windows.net", container: testContainer, protocol: sas.ProtocolHTTPS,
		fetchKey: func(_ context.Context, start, expiry time.Time) (signFunc, error) {
			calls = append(calls, struct{ start, expiry time.Time }{start, expiry})
			if fail {
				return nil, errors.New("no role")
			}
			return signer, nil
		}}
	c.now = at("2027-03-10T10:00:00Z")
	assertEq(t, c.Health(), HealthKeyMissing)
	if c.ReadURL(context.Background(), testPath, "a.pdf", ReadTTL) != nil {
		t.Fatal("signed without a key")
	}

	c.refreshKey(context.Background())
	if len(calls) != 1 {
		t.Fatalf("calls = %d", len(calls))
	}
	// The key starts before today's midnight, so it covers every SAS start of the day, and its whole window
	// stays under Azure's 7 days.
	assertEq(t, calls[0].start.Format(time.RFC3339), "2027-03-09T23:30:00Z")
	assertEq(t, calls[0].expiry.Format(time.RFC3339), "2027-03-16T23:25:00Z")
	if span := calls[0].expiry.Sub(calls[0].start); span >= 7*day {
		t.Fatalf("key window = %v, want under 7 days", span)
	}
	assertEq(t, c.Health(), HealthOK)
	if c.ReadURL(context.Background(), testPath, "a.pdf", ReadTTL) == nil {
		t.Fatal("no URL with a key")
	}

	c.now = at("2027-03-13T10:00:00Z") // 3 days 13 h left: keep the key
	c.refreshKey(context.Background())
	if len(calls) != 1 {
		t.Fatalf("renewed too early: %d", len(calls))
	}
	c.now = at("2027-03-14T00:00:00Z") // under 72 h left: renew
	c.refreshKey(context.Background())
	if len(calls) != 2 {
		t.Fatalf("not renewed: %d", len(calls))
	}

	fail = true
	c.now = at("2027-03-27T00:00:00Z") // key long expired and renewal fails
	c.refreshKey(context.Background())
	assertEq(t, c.Health(), HealthKeyMissing)
	if c.ReadURL(context.Background(), testPath, "a.pdf", ReadTTL) != nil {
		t.Fatal("signed with an expired key")
	}
}

func TestKeyRetryBackoff(t *testing.T) {
	signer := newSharedKeyClient(t, "https://acc.blob.core.windows.net", testContainer).sign
	fails := 0
	deadlines := 0
	c := &Client{accountURL: "https://acc.blob.core.windows.net", container: testContainer, protocol: sas.ProtocolHTTPS, timeout: time.Second,
		fetchKey: func(ctx context.Context, _, _ time.Time) (signFunc, error) {
			if _, ok := ctx.Deadline(); ok {
				deadlines++
			}
			if fails > 0 {
				fails--
				return nil, errors.New("no network")
			}
			return signer, nil
		}}
	c.now = at("2027-03-10T10:00:00Z")
	fails = 9
	var waits []time.Duration
	for range 9 {
		waits = append(waits, c.refreshKey(context.Background()))
	}
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour, time.Hour}
	for i := range want {
		if waits[i] != want[i] {
			t.Fatalf("failure %d waits %v, want %v (all %v)", i+1, waits[i], want[i], waits)
		}
	}
	if next := c.refreshKey(context.Background()); next != time.Hour || c.Health() != HealthOK {
		t.Fatalf("after success: wait %v, health %s", next, c.Health())
	}
	if deadlines != 10 {
		t.Fatalf("fetches with a deadline = %d of 10", deadlines)
	}
	fails = 1
	c.now = at("2027-03-15T11:00:00Z") // renewal due; it fails, and the backoff starts over
	if next := c.refreshKey(context.Background()); next != time.Minute {
		t.Fatalf("first failure after a success waits %v", next)
	}
}

// Health says whether a URL can be signed right now, so it follows the key's end by the read lifetime.
func TestHealthMatchesSigning(t *testing.T) {
	signer := newSharedKeyClient(t, "https://acc.blob.core.windows.net", testContainer).sign
	c := &Client{accountURL: "https://acc.blob.core.windows.net", container: testContainer, protocol: sas.ProtocolHTTPS,
		fetchKey: func(context.Context, time.Time, time.Time) (signFunc, error) { return signer, nil }}
	c.now = at("2027-03-10T10:00:00Z")
	c.refreshKey(context.Background()) // key until 2027-03-16T23:25

	c.now = at("2027-03-16T23:09:00Z") // a 15-minute URL still ends inside the key
	assertEq(t, c.Health(), HealthOK)
	if c.ReadURL(context.Background(), testPath, "a.pdf", ReadTTL) == nil {
		t.Fatal("no URL while the key covers it")
	}
	c.now = at("2027-03-16T23:20:00Z") // the key is valid, but a URL from now would outlive it
	if c.ReadURL(context.Background(), testPath, "a.pdf", ReadTTL) != nil {
		t.Fatal("signed past the key's end")
	}
	assertEq(t, c.Health(), HealthKeyMissing)
	if c.ReadURL(context.Background(), testPath, "a.pdf", 3*time.Minute) == nil {
		t.Fatal("a shorter URL that fits the key was refused")
	}
}

// TM-19: every URL signed is logged once, through the request's context, with the file's id and when the URL
// expires, and nothing that names the file or carries the URL. A delegation-key URL carries its own id (scid),
// which Azure's storage logs record on each read, and the log line has the same id; a shared-key URL has none.
func TestReadURLLogsEachSignedURL(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	lines := func() []map[string]any {
		var out []map[string]any
		for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			var m map[string]any
			if err := json.Unmarshal([]byte(l), &m); err != nil {
				t.Fatalf("log line %q: %v", l, err)
			}
			out = append(out, m)
		}
		buf.Reset()
		return out
	}
	wantID := strings.TrimSuffix(path.Base(testPath), ".pdf")

	shared := newSharedKeyClient(t, "http://127.0.0.1:10000/devstoreaccount1", testContainer)
	shared.now = at("2027-03-10T10:00:30Z")
	u := *shared.ReadURL(context.Background(), testPath, "Q1 receipt.pdf", 15*time.Minute)
	got := lines()
	if len(got) != 1 || got[0]["msg"] != "evidence_url_signed" || got[0]["evidenceId"] != wantID ||
		got[0]["expiresAt"] != "2027-03-10T10:15:30Z" || got[0]["scid"] != nil || parsedQuery(t, u).Get("scid") != "" {
		t.Fatalf("shared key: log %v, url %s; want one evidence_url_signed line with the id and expiry, no scid", got, u)
	}

	signer := newSharedKeyClient(t, "https://acc.blob.core.windows.net", testContainer).sign
	c := &Client{accountURL: "https://acc.blob.core.windows.net", container: testContainer, protocol: sas.ProtocolHTTPS,
		fetchKey: func(context.Context, time.Time, time.Time) (signFunc, error) { return signer, nil }}
	c.now = at("2027-03-10T10:00:00Z")
	c.refreshKey(context.Background())
	buf.Reset()
	first := parsedQuery(t, *c.ReadURL(context.Background(), testPath, "Q1 receipt.pdf", ReadTTL)).Get("scid")
	second := parsedQuery(t, *c.ReadURL(context.Background(), testPath, "Q1 receipt.pdf", ReadTTL)).Get("scid")
	got = lines()
	if first == "" || first == second || len(got) != 2 || got[0]["scid"] != first || got[1]["scid"] != second {
		t.Fatalf("delegation key: scids %q, %q, log %v; want a new scid per URL, the same one in its log line", first, second, got)
	}
	raw := buf.String() + fmt.Sprint(got)
	for _, leak := range []string{"receipt", "sig=", "acc.blob", testPath} {
		if strings.Contains(raw, leak) {
			t.Fatalf("the log holds %q: %v", leak, got)
		}
	}
}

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
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

const (
	testContainer = "rewards-evidence"
	testID        = "0192f3c4-7d1e-7a40-9b2c-5e8f1a2b3c4d"
	testInstall   = "6ccd780c-baba-1026-9564-5b8c656024db"
	testPath      = "claims/" + testInstall + "/2027/03/" + testID + ".pdf"
)

type recorded struct {
	method, path string
	header       http.Header
	body         []byte
}

// fakeBlob stands in for Blob storage: it records every request and answers
// with the status the test set for that path (201 by default).
func fakeBlob(t *testing.T, status map[string]int) (*httptest.Server, func() []recorded) {
	t.Helper()
	var mu sync.Mutex
	var reqs []recorded
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, recorded{r.Method, r.URL.Path, r.Header.Clone(), b})
		mu.Unlock()
		code := http.StatusCreated
		if s, ok := status[r.URL.Path]; ok {
			code = s
		}
		switch code {
		case http.StatusConflict:
			w.Header().Set("x-ms-error-code", "BlobAlreadyExists")
		case http.StatusNotFound:
			w.Header().Set("x-ms-error-code", "BlobNotFound")
		case http.StatusInternalServerError:
			w.Header().Set("x-ms-error-code", "InternalError")
		}
		w.WriteHeader(code)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []recorded {
		mu.Lock()
		defer mu.Unlock()
		return append([]recorded(nil), reqs...)
	}
}

func TestEvidencePut(t *testing.T) {
	clash := "claims/2027/03/0192f3c4-7d1e-7a40-9b2c-5e8f1a2b3c4e.pdf"
	broken := "claims/2027/03/0192f3c4-7d1e-7a40-9b2c-5e8f1a2b3c4f.pdf"
	srv, reqs := fakeBlob(t, map[string]int{
		"/devstoreaccount1/" + testContainer + "/" + clash:  http.StatusConflict,
		"/devstoreaccount1/" + testContainer + "/" + broken: http.StatusInternalServerError,
	})
	c := newSharedKeyClient(t, srv.URL+"/devstoreaccount1", testContainer)

	// What it logs is captured: a failed upload must not put the request URL, a name or a signature there.
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	const fileName = `Q1 "receipt".pdf`
	if err := c.Put(context.Background(), testPath, pdfBytes, fileName); err != nil {
		t.Fatal(err)
	}
	got := reqs()
	if len(got) != 1 {
		t.Fatalf("requests = %d", len(got))
	}
	r := got[0]
	assertEq(t, r.method, http.MethodPut)
	assertEq(t, r.path, "/devstoreaccount1/"+testContainer+"/"+testPath)
	assertEq(t, r.header.Get("If-None-Match"), "*")
	assertEq(t, r.header.Get("x-ms-blob-type"), "BlockBlob")
	assertEq(t, r.header.Get("x-ms-blob-content-type"), "application/pdf")
	assertEq(t, r.header.Get("x-ms-blob-content-disposition"), `attachment; filename="Q1 _receipt_.pdf"; filename*=UTF-8''Q1%20%22receipt%22.pdf`)
	if !bytes.Equal(r.body, pdfBytes) {
		t.Fatal("body changed on the way")
	}

	if err := c.Put(context.Background(), clash, pdfBytes, fileName); err == nil || !strings.Contains(err.Error(), "409 BlobAlreadyExists") {
		t.Fatalf("a name clash = %v, want it reported with its code", err)
	}
	err := c.Put(context.Background(), broken, pdfBytes, fileName)
	if err == nil || !strings.Contains(err.Error(), "500 InternalError") {
		t.Fatalf("500 = %v", err)
	}
	for _, leak := range []string{"?", "sig=", srv.URL, "receipt"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("error leaks %q: %v", leak, err)
		}
	}
	if n := len(reqs()); n != 3 {
		t.Fatalf("retried: %d requests", n)
	}
	if logs.Len() != 0 {
		t.Fatalf("the client logged: %s", logs.String())
	}
}

// TM-21: the stored disposition saves the file under the sniffed type's extension (the path's), whatever its name.
func TestEvidencePutDownloadName(t *testing.T) {
	srv, reqs := fakeBlob(t, nil)
	c := newSharedKeyClient(t, srv.URL+"/devstoreaccount1", testContainer)
	if err := c.Put(context.Background(), testPath, pdfBytes, "claim.hta"); err != nil {
		t.Fatal(err)
	}
	got := reqs()
	if len(got) != 1 {
		t.Fatalf("requests = %d", len(got))
	}
	assertEq(t, got[0].header.Get("x-ms-blob-content-disposition"), `attachment; filename="claim.hta.pdf"`)
}

// The path's extension is the one source of the blob's content type and the download name's extension: each
// accepted type is stored as its own, and a path with no accepted extension is refused before any request.
func TestEvidencePutTypeFromPath(t *testing.T) {
	srv, reqs := fakeBlob(t, nil)
	c := newSharedKeyClient(t, srv.URL+"/devstoreaccount1", testContainer)
	for ext, ct := range contentTypes {
		p := strings.TrimSuffix(testPath, ".pdf") + "." + ext
		if err := c.Put(context.Background(), p, pdfBytes, "receipt"); err != nil {
			t.Fatal(err)
		}
		got := reqs()
		r := got[len(got)-1]
		assertEq(t, r.header.Get("x-ms-blob-content-type"), ct)
		assertEq(t, r.header.Get("x-ms-blob-content-disposition"), `attachment; filename="receipt.`+ext+`"`)
	}
	before := len(reqs())
	for _, p := range []string{"claims/2027/03/a.hta", "claims/2027/03/a", "claims/2027/03/a.PDF"} {
		if err := c.Put(context.Background(), p, pdfBytes, "receipt"); err == nil {
			t.Errorf("Put(%q) = nil, want it refused: no accepted extension", p)
		}
	}
	if n := len(reqs()); n != before {
		t.Fatalf("%d requests for refused paths, want none", n-before)
	}
}

func TestEvidenceDelete(t *testing.T) {
	const gone = "claims/2027/03/0192f3c4-7d1e-7a40-9b2c-5e8f1a2b3c50.pdf"
	const broken = "claims/2027/03/0192f3c4-7d1e-7a40-9b2c-5e8f1a2b3c51.pdf"
	srv, reqs := fakeBlob(t, map[string]int{
		"/devstoreaccount1/" + testContainer + "/" + testPath: http.StatusAccepted,
		"/devstoreaccount1/" + testContainer + "/" + gone:     http.StatusNotFound,
		"/devstoreaccount1/" + testContainer + "/" + broken:   http.StatusInternalServerError,
	})
	c := newSharedKeyClient(t, srv.URL+"/devstoreaccount1", testContainer)
	ctx := context.Background()

	if err := c.Delete(ctx, testPath); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, gone); err != nil {
		t.Fatalf("already gone = %v, want nil", err)
	}
	err := c.Delete(ctx, broken)
	if err == nil || !strings.Contains(err.Error(), "500 InternalError") || strings.Contains(err.Error(), "?") {
		t.Fatalf("a 500 delete = %v", err)
	}
	got := reqs()
	if len(got) != 3 || got[0].method != http.MethodDelete || got[0].path != "/devstoreaccount1/"+testContainer+"/"+testPath {
		t.Fatalf("requests = %+v", got)
	}
	if err := Disabled().Delete(ctx, testPath); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("disabled delete = %v", err)
	}
}

func TestDescribeKeepsReasonsNotQueries(t *testing.T) {
	ue := &url.Error{Op: "Put", URL: "https://acc.blob.core.windows.net/c/p.pdf?sv=1&sig=SECRET",
		Err: errors.New("dial tcp: lookup acc.blob.core.windows.net: no such host")}
	got := describe("upload", ue).Error()
	if !strings.Contains(got, "no such host") || strings.Contains(got, "SECRET") || strings.Contains(got, "sig=") {
		t.Fatalf("url error = %q", got)
	}
	auth := errors.New("ClientSecretCredential authentication failed\nPOST https://login.microsoftonline.com/t/oauth2/v2.0/token?a=b\nAADSTS7000215: Invalid client secret provided.")
	got = describe("delegation key", auth).Error()
	if !strings.Contains(got, "AADSTS7000215") || strings.Contains(got, "?a=b") {
		t.Fatalf("auth error = %q", got)
	}
	timeout := describe("upload", &url.Error{Op: "Put", URL: "https://x/y?sig=SECRET", Err: context.DeadlineExceeded})
	if !errors.Is(timeout, context.DeadlineExceeded) || strings.Contains(timeout.Error(), "SECRET") {
		t.Fatalf("timeout = %v", timeout)
	}
}

func TestNewRefusesBadSettings(t *testing.T) {
	for name, cfg := range map[string]Config{
		"no URL":          {Container: testContainer},
		"URL no host":     {AccountURL: "not a url", Container: testContainer},
		"no container":    {AccountURL: "https://acc.blob.core.windows.net"},
		"bad account key": {AccountURL: "http://127.0.0.1:10000/devstoreaccount1", Container: testContainer, AccountKey: "***"},
	} {
		if c, err := New(cfg); err == nil {
			t.Errorf("%s: accepted (%+v)", name, c)
		}
	}
	// Building a client calls nothing: the first key is fetched by Start.
	for name, cfg := range map[string]Config{
		"managed identity":       {AccountURL: "https://acc.blob.core.windows.net", Container: testContainer},
		"user-assigned identity": {AccountURL: "https://acc.blob.core.windows.net", Container: testContainer, ClientID: "c"},
		"app registration": {AccountURL: "https://acc.blob.core.windows.net", Container: testContainer,
			TenantID: "t", ClientID: "c", ClientSecret: "s"},
	} {
		c, err := New(cfg)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		// No key has been fetched yet, so nothing can be signed.
		assertEq(t, c.Health(), HealthKeyMissing)
		if c.ReadURL(context.Background(), testPath, "a.pdf", ReadTTL) != nil {
			t.Errorf("%s: signed without a key", name)
		}
	}
}

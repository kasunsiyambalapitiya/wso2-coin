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
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// blobXML is one <Blob> of a List Blobs answer.
func blobXML(name string, modified time.Time) string {
	return fmt.Sprintf(`<Blob><Name>%s</Name><Properties><Last-Modified>%s</Last-Modified><Content-Length>10</Content-Length></Properties></Blob>`,
		name, modified.UTC().Format(http.TimeFormat))
}

// listServer answers List Blobs from pages keyed by the request's marker ("" for the first), and records the
// queries it saw.
func listServer(t *testing.T, pages map[string]string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.RawQuery)
		mu.Unlock()
		page, ok := pages[r.URL.Query().Get("marker")]
		if !ok {
			w.Header().Set("x-ms-error-code", "InternalError")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8"?><EnumerationResults ContainerName="`+testContainer+`">`+page+`</EnumerationResults>`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), queries...)
	}
}

// List walks every page under the prefix and returns each blob's path and when it last changed; a blob with no
// modified time is skipped, because the cleanup job could not tell how old it is.
func TestEvidenceList(t *testing.T) {
	old := time.Date(2027, 3, 1, 8, 0, 0, 0, time.UTC)
	young := time.Date(2027, 3, 9, 18, 30, 0, 0, time.UTC)
	pages := map[string]string{
		"": `<Prefix>claims/</Prefix><Blobs>` + blobXML("claims/2027/03/a.pdf", old) +
			`<Blob><Name>claims/2027/03/no-time.pdf</Name><Properties></Properties></Blob>` +
			`</Blobs><NextMarker>page2</NextMarker>`,
		"page2": `<Blobs>` + blobXML("claims/2027/03/b.png", young) + `</Blobs><NextMarker/>`,
	}
	srv, queries := listServer(t, pages)
	c := newSharedKeyClient(t, srv.URL+"/devstoreaccount1", testContainer)

	got, err := c.List(context.Background(), "claims/")
	if err != nil {
		t.Fatal(err)
	}
	want := []StoredBlob{{Path: "claims/2027/03/a.pdf", Modified: old}, {Path: "claims/2027/03/b.png", Modified: young}}
	if len(got) != len(want) {
		t.Fatalf("listed %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i].Path != want[i].Path || !got[i].Modified.Equal(want[i].Modified) {
			t.Errorf("blob %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	q := queries()
	if len(q) != 2 || !strings.Contains(q[0], "prefix=claims%2F") || strings.Contains(q[0], "marker") || !strings.Contains(q[1], "marker=page2") {
		t.Fatalf("queries %v, want the prefix on both and the marker on the second", q)
	}
}

func TestEvidenceListFailsWithoutLeaking(t *testing.T) {
	srv, _ := listServer(t, map[string]string{})
	c := newSharedKeyClient(t, srv.URL+"/devstoreaccount1", testContainer)
	_, err := c.List(context.Background(), "claims/")
	if err == nil || !strings.Contains(err.Error(), "500 InternalError") {
		t.Fatalf("a failed listing = %v, want its status and code", err)
	}
	for _, leak := range []string{"?", "sig=", srv.URL} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("error leaks %q: %v", leak, err)
		}
	}
	if _, err := Disabled().List(context.Background(), "claims/"); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("a disabled client listed: %v", err)
	}
}

// EnsureContainer is the local seed's way to create the emulator's container: an existing one is fine.
func TestEvidenceEnsureContainer(t *testing.T) {
	const containerPath = "/devstoreaccount1/" + testContainer
	for name, tc := range map[string]struct {
		status  int
		wantErr string
	}{
		"created":        {http.StatusCreated, ""},
		"already exists": {http.StatusConflict, ""},
		"storage down":   {http.StatusInternalServerError, "500 InternalError"},
	} {
		t.Run(name, func(t *testing.T) {
			var gotQuery string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut && r.URL.Path == containerPath {
					gotQuery = r.URL.RawQuery
				}
				switch tc.status {
				case http.StatusConflict:
					w.Header().Set("x-ms-error-code", "ContainerAlreadyExists")
				case http.StatusInternalServerError:
					w.Header().Set("x-ms-error-code", "InternalError")
				}
				w.WriteHeader(tc.status)
			}))
			t.Cleanup(srv.Close)
			c := newSharedKeyClient(t, srv.URL+"/devstoreaccount1", testContainer)
			err := c.EnsureContainer(context.Background())
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("EnsureContainer = %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("EnsureContainer = %v, want %q", err, tc.wantErr)
			}
			if !strings.Contains(gotQuery, "restype=container") {
				t.Fatalf("query %q, want a create of the container", gotQuery)
			}
		})
	}
	if err := Disabled().EnsureContainer(context.Background()); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("a disabled client created a container: %v", err)
	}
}

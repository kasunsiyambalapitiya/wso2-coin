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
	"log/slog"
	pathpkg "path"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/sas"
	"github.com/google/uuid"
)

const (
	day = 24 * time.Hour
	// ReadTTL is how long a read URL works (backend-spec §8.4). Evidence is personal, so a URL is signed per
	// request and never cached or shared.
	ReadTTL = 15 * time.Minute
	// sasLead starts a SAS a little before now, so a clock that runs behind Azure's does not refuse it.
	sasLead = 5 * time.Minute
	// Delegation keys: Azure allows 7 days. The key starts before today's midnight, so it covers the start of
	// every SAS signed today, and its whole window, start to expiry, stays just under 7 days. It is renewed
	// with 3 days left.
	keyLead       = 30 * time.Minute
	keyLifetime   = 7*day - 5*time.Minute
	keyRenewBelow = 72 * time.Hour
	keyCheckEvery = time.Hour
	keyErrLogGap  = time.Minute
	// After a failed fetch, try again soon: 1 min, doubling up to the hourly check.
	keyRetryFirst = time.Minute
)

// ReadURL is the signed, read-only URL of one file, valid for ttl from now: sr=b (this blob only), sp=r, a
// response disposition that makes it a download saved under the file's DownloadName (rscd), and the type its
// bytes were found to be as the response's content type (rsct). Both come from the path's extension, which is
// the sniffed type, so a file stored before the download name was fixed is covered too. It is nil when evidence
// storage is off, no key is held that lasts that long, ttl is not positive, or path is not an evidence path.
//
// Each URL it signs is logged once, evidence_url_signed, through ctx, so the line carries the request's
// correlationID and userID: the file's id, when the URL expires, and, with a delegation key, the URL's own id
// (scid), which Azure's storage logs record on every read made with it. Who was given a link to which file can be
// traced to its downloads that way (security review TM-19). A shared-key SAS (the local emulator) cannot carry
// a scid, so its line has none. The line holds no name and no URL.
func (c *Client) ReadURL(ctx context.Context, path, fileName string, ttl time.Duration) *string {
	if c.disabled || ttl <= 0 {
		return nil
	}
	if !ValidPath(path) {
		slog.WarnContext(ctx, "evidence_bad_path") // the path itself is not logged: it is not one of ours
		return nil
	}
	now := c.clock().UTC().Truncate(time.Second)
	expiry := now.Add(ttl)
	c.mu.Lock()
	sign, until := c.sign, c.signUntil
	c.mu.Unlock()
	if sign == nil || (!until.IsZero() && until.Before(expiry)) {
		return nil
	}
	values := sas.BlobSignatureValues{
		Protocol:           c.protocol,
		StartTime:          now.Add(-sasLead),
		ExpiryTime:         expiry,
		Permissions:        (&sas.BlobPermissions{Read: true}).String(),
		ContainerName:      c.container,
		BlobName:           path,
		ContentDisposition: contentDisposition(DownloadName(fileName, extOf(path))),
		ContentType:        contentTypes[extOf(path)],
	}
	if c.fetchKey != nil { // a user delegation SAS; a shared-key one has no scid
		values.CorrelationID = uuid.NewString()
	}
	q, err := sign(values)
	if err != nil {
		slog.ErrorContext(ctx, "evidence_sign_failed", "err", err)
		return nil
	}
	attrs := []any{"evidenceId", strings.TrimSuffix(pathpkg.Base(path), pathpkg.Ext(path)), "expiresAt", expiry}
	if values.CorrelationID != "" {
		attrs = append(attrs, "scid", values.CorrelationID)
	}
	slog.InfoContext(ctx, "evidence_url_signed", attrs...)
	u := c.accountURL + "/" + c.container + "/" + path + "?" + q.Encode()
	return &u
}

// Start fetches the first delegation key and keeps it fresh until ctx ends. It does nothing with a shared key
// or when evidence storage is off.
func (c *Client) Start(ctx context.Context) {
	if c.disabled || c.fetchKey == nil {
		return
	}
	go func() {
		t := time.NewTimer(c.refreshKey(ctx))
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				t.Reset(c.refreshKey(ctx))
			}
		}
	}()
}

// refreshKey gets a new delegation key when there is none or less than three days are left on it, and says how
// long to wait before checking again: an hour normally, less after a failure so URLs come back soon.
func (c *Client) refreshKey(ctx context.Context) time.Duration {
	now := c.clock().UTC()
	c.mu.Lock()
	fresh := c.sign != nil && c.signUntil.Sub(now) >= keyRenewBelow
	c.mu.Unlock()
	if fresh {
		return keyCheckEvery
	}
	start := now.Truncate(day).Add(-keyLead)
	expiry := start.Add(keyLifetime)
	fetchCtx, cancel := context.WithTimeout(ctx, c.fetchTimeout())
	sign, err := c.fetchKey(fetchCtx, start, expiry)
	cancel()
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		if now.Sub(c.keyErrLog) >= keyErrLogGap {
			slog.Error("evidence_key_failed", "err", err)
			c.keyErrLog = now
		}
		c.keyRetry = min(max(2*c.keyRetry, keyRetryFirst), keyCheckEvery)
		return c.keyRetry
	}
	c.sign, c.signUntil, c.keyRetry = sign, expiry, 0
	return keyCheckEvery
}

func (c *Client) fetchTimeout() time.Duration {
	if c.timeout > 0 {
		return c.timeout
	}
	return 25 * time.Second
}

// keyUsable: a URL signed now can be (it needs the key until it expires). The caller holds c.mu.
func (c *Client) keyUsable(now time.Time) bool {
	return c.sign != nil && (c.signUntil.IsZero() || !c.signUntil.Before(now.UTC().Add(ReadTTL)))
}

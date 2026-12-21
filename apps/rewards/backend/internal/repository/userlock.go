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

package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
)

// userLock takes the MySQL user lock rewards:<the first 16 hex characters of SHA2(DATABASE(), 256)>:<suffix> on conn,
// waiting up to wait seconds, and returns the function that lets it go; busy when the lock is not free within the
// wait. A user lock belongs to the server, not to a database, so the name carries the database, as the job locks' does
// (WithJobLock); MySQL allows 64 characters, so suffix has 39. The lock belongs to the connection: a transaction that
// must run under it runs on conn (inTxOn), and the caller lets it go when that transaction is over, committed or not.
// A connection whose lock may still be held when the release fails is dropped, not returned to the pool: its next
// user would inherit it.
func userLock(ctx context.Context, conn *sql.Conn, suffix string, wait int, busy error) (release func(), err error) {
	var name string
	if err := conn.QueryRowContext(ctx,
		"SELECT CONCAT('rewards:', LEFT(SHA2(DATABASE(), 256), 16), ':', ?)", suffix).Scan(&name); err != nil {
		return nil, err
	}
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, ?)", name, wait).Scan(&got); err != nil {
		return nil, err
	}
	if !got.Valid || got.Int64 != 1 {
		return nil, busy
	}
	return func() {
		var released sql.NullInt64
		if err := conn.QueryRowContext(context.WithoutCancel(ctx), "SELECT RELEASE_LOCK(?)", name).Scan(&released); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}, nil
}

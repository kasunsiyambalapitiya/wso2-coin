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
	"errors"
	"fmt"
	"strings"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
)

// The locks of a catalog write, always taken in this order, so two writes never wait for each other in a circle:
//
//  1. for a write to the set of categories (a create, a move, a retire, a restore or a delete of a category, and
//     the seed) and for every create and every delete of an item of any kind, the database's category lock, a
//     MySQL user lock (categories have no parent row to lock; a create and a delete of one slug under two parents
//     share no row, and the lock is what makes them serial, see newSlug);
//  2. the item's parent row, FOR UPDATE (a sub-category's category, an activity's sub-category): the lock every
//     create, move, retire, restore and delete under that parent takes, so they are serial and a check of the
//     parent's children cannot be overtaken;
//  3. the item's siblings (a move renumbers them all), then
//  4. the item's own row (a category's LockCategory also locks its rw_category_icons row, when there is one; with no
//     row there is nothing to lock, and the service's READ COMMITTED transactions take no gap lock for it).
//
// A write skips a step it has no use for, never reorders them.

// categorySetLock is the suffix of the category lock's name. A user lock belongs to the server, not to a database,
// so the name carries the database as the job locks' does (WithJobLock):
// rewards:<the first 16 hex characters of SHA2(DATABASE(), 256)>:catalog-categories, 43 characters of MySQL's 64
// (8 for "rewards:", 16, 1 for the colon and 18 for the suffix).
const categorySetLock = "catalog-categories"

// categorySetWait is how many seconds a write waits for the category lock (Store.categoryWait starts as this). A
// write holds it for a few statements, so a wait this long means something is stuck, and the caller is told to try
// again; it is well inside the server's 60 s write timeout.
const categorySetWait = 10

// ErrCategorySetBusy: the category lock was not free for the wait (categorySetWait seconds). A write that takes it
// (a create or a delete of any item, a move, retire or restore of a category) refuses with this, and the caller may
// try again (503 in a handler).
var ErrCategorySetBusy = errors.New("the catalog's category lock is held by another write")

// categorySetTx runs fn as a catalog write that holds the category lock (the first of the locks above), on one
// connection: the lock belongs to the connection, so the transaction, and every retry of it after a deadlock, runs
// on the same one, and the lock is let go when the transaction is over, committed or not.
func (s *Store) categorySetTx(ctx context.Context, a Actor, fn func(w catalogWrite) error) error {
	a, err := checkActor(a) // before any lock is taken for nothing
	if err != nil {
		return err
	}
	return s.withCategoryLock(ctx, func(conn *sql.Conn) error { return s.catalogTxOn(ctx, conn, a, fn) })
}

// withCategoryLock runs fn on a connection that holds the category lock, and lets the lock go when fn returns.
// ErrCategorySetBusy when the lock is not free within the wait. SeedCatalog takes it too, though it is no catalog
// write (it has no actor and writes no audit row): it must not read an empty catalog while a create of the first
// category is under way.
func (s *Store) withCategoryLock(ctx context.Context, fn func(conn *sql.Conn) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	release, err := lockCategorySet(ctx, conn, s.categoryWait)
	if err != nil {
		return err
	}
	defer release()
	return fn(conn)
}

// slugTx is the transaction of a delete of an item of kind k (a create calls categorySetTx itself): it holds the
// category lock whatever the kind, so that a delete and a create of the same slug under another parent are serial
// (newSlug). Any other kind is refused.
func (s *Store) slugTx(ctx context.Context, k catalog.Kind, a Actor, fn func(w catalogWrite) error) error {
	switch k {
	case catalog.KindCategory, catalog.KindSubcategory, catalog.KindActivity:
		return s.categorySetTx(ctx, a, fn)
	}
	return fmt.Errorf("unknown catalog kind %q", k)
}

// catalogTxFor is the transaction of a move, a retire or a restore of an item of kind k: one that holds the category
// lock for a category, and a plain one for a sub-category or an activity. Any other kind is refused.
func (s *Store) catalogTxFor(ctx context.Context, k catalog.Kind, a Actor, fn func(w catalogWrite) error) error {
	switch k {
	case catalog.KindCategory:
		return s.categorySetTx(ctx, a, fn)
	case catalog.KindSubcategory, catalog.KindActivity:
		return s.catalogTx(ctx, a, fn)
	}
	return fmt.Errorf("unknown catalog kind %q", k)
}

// lockCategorySet takes the category lock on conn, waiting up to wait seconds, and returns the function that lets it
// go. A connection whose lock may still be held when the release fails is dropped, not returned to the pool: its
// next user would inherit it.
func lockCategorySet(ctx context.Context, conn *sql.Conn, wait int) (release func(), err error) {
	var name string
	if err := conn.QueryRowContext(ctx,
		"SELECT CONCAT('rewards:', LEFT(SHA2(DATABASE(), 256), 16), ':', ?)", categorySetLock).Scan(&name); err != nil {
		return nil, err
	}
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, ?)", name, wait).Scan(&got); err != nil {
		return nil, err
	}
	if !got.Valid || got.Int64 != 1 {
		return nil, ErrCategorySetBusy
	}
	return func() {
		var released sql.NullInt64
		if err := conn.QueryRowContext(context.WithoutCancel(ctx), "SELECT RELEASE_LOCK(?)", name).Scan(&released); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}, nil
}

// parentRow is the locked parent of an item: its id and whether it is active. A category has none (id "").
type parentRow struct {
	id     string
	active bool
}

// lockParent takes the row lock of the parent of the item k, id (step 2 above) and returns it. The parent of an
// item never changes, so it is read without a lock first. ErrNotFound for an item, or a parent, that is not there.
func (w catalogWrite) lockParent(k catalog.Kind, id string) (parentRow, error) {
	switch k {
	case catalog.KindSubcategory:
		parent, err := w.q.GetSubcategoryParent(w.ctx, id)
		if err != nil {
			return parentRow{}, notFound(err)
		}
		row, err := w.q.LockCategory(w.ctx, parent)
		return parentRow{id: parent, active: row.Active}, notFound(err)
	case catalog.KindActivity:
		parent, err := w.q.GetActivityParent(w.ctx, id)
		if err != nil {
			return parentRow{}, notFound(err)
		}
		row, err := w.q.LockSubcategory(w.ctx, parent)
		return parentRow{id: parent, active: row.Active}, notFound(err)
	}
	return parentRow{}, nil
}

// checkActor trims and lower-cases an actor's email and name; an audit row must name someone.
func checkActor(a Actor) (Actor, error) {
	a.Email, a.Name = strings.ToLower(strings.TrimSpace(a.Email)), strings.TrimSpace(a.Name)
	if a.Email == "" {
		return a, errors.New("a catalog write needs an actor")
	}
	return a, nil
}

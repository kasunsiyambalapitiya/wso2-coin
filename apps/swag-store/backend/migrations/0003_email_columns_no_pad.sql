-- Copyright (c) 2026 WSO2 LLC. (https://www.wso2.com).
--
-- WSO2 LLC. licenses this file to you under the Apache License,
-- Version 2.0 (the "License"); you may not use this file except
-- in compliance with the License.
-- You may obtain a copy of the License at
--
-- http://www.apache.org/licenses/LICENSE-2.0
--
-- Unless required by applicable law or agreed to in writing,
-- software distributed under the License is distributed on an
-- "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
-- KIND, either express or implied.  See the License for the
-- specific language governing permissions and limitations
-- under the License.

-- The user_email columns of swag_cart_lines, swag_orders and swag_stock_alerts compared with utf8mb4_bin, which is a
-- PAD SPACE collation in MySQL 8.4: 'a@x.com' = 'a@x.com ' is true, so an address with a trailing space was the
-- same cart, order owner or alert owner as the one without. utf8mb4_0900_bin is the same byte-for-byte comparison
-- with NO PAD, so a trailing space is a difference, like a different case or accent.
-- Each MODIFY repeats the column's type and NOT NULL exactly (none has a default or a comment, and none is part of
-- a foreign key; each sits in unique or plain indexes). MySQL cannot change this in place (ALGORITHM=INPLACE is
-- refused), so each ALTER copies its table and writes to it wait until it ends; the tables are small.
-- Going from PAD SPACE to NO PAD only makes values more distinct, so no stored row can start to collide on
-- cart_lines_user_variant_uq, orders_idempotency_uq or stock_alerts_pending_uq. Applying the same MODIFY
-- again changes nothing, so a run stopped inside this file is replayed safely.
-- 0001 still names utf8mb4_bin in its header and column lines; it stays as it was applied, and this file is what
-- sets the collation.

ALTER TABLE swag_cart_lines
    MODIFY user_email VARCHAR(320) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL;

ALTER TABLE swag_orders
    MODIFY user_email VARCHAR(320) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL;

ALTER TABLE swag_stock_alerts
    MODIFY user_email VARCHAR(320) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL;

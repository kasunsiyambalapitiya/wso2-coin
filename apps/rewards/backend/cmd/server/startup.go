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

package main

import "log/slog"

// warnDecodeOnly says at startup that tokens are decoded without a signature check, and, when the database is not
// on this machine, that a hand-made token can then act on that database's data: the server listens on 127.0.0.1
// only (ListenHost), so only someone on this machine can send one. A remote database is allowed in this mode for
// a run that debugs against Stage data (security review TM-6). It says nothing with the validator on.
func warnDecodeOnly(cfg *Config) {
	if cfg.Auth.ValidatorEnabled {
		return
	}
	slog.Warn("AUTH_TOKEN_VALIDATOR_ENABLED=false: tokens are decoded without a signature check (local only); listening on 127.0.0.1 only")
	if !cfg.DB.Loopback {
		slog.Warn("AUTH_TOKEN_VALIDATOR_ENABLED=false with a database that is not on this machine: any token made on this machine can read and change its data", "dbHost", cfg.DB.Host)
	}
}

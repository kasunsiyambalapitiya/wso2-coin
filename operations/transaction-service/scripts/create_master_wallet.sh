#!/usr/bin/env bash
# Copyright (c) 2026 WSO2 LLC. (https://www.wso2.com).
#
# WSO2 LLC. licenses this file to you under the Apache License,
# Version 2.0 (the "License"); you may not use this file except
# in compliance with the License.
# You may obtain a copy of the License at
#
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing,
# software distributed under the License is distributed on an
# "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
# KIND, either express or implied.  See the License for the
# specific language governing permissions and limitations
# under the License.

# Creates an empty wallet and maps an API client to it in client_master_wallet.
#
#   ./scripts/create_master_wallet.sh [env-file]     (default: .env of this service)
#
# Reads DB_*, ENCRYPTION_KEY and MASTER_WALLET_* from the env file only; exported shell
# variables are ignored. Needs the MySQL client and Node.js. Node does the AES-256-GCM
# step, which neither MySQL nor the openssl command supports.

set -euo pipefail

ENV_FILE="${1:-$(dirname "$0")/../.env}"

die() {
  echo "error: $*" >&2
  exit 1
}

# env_value KEY [DEFAULT] prints KEY's value from the env file. The file is parsed, not
# sourced, so spaces and characters such as $ or & in a password are taken literally.
env_value() {
  local value
  value=$(tr -d '\r' < "$ENV_FILE" | sed -n "s/^[[:space:]]*\(export[[:space:]]\{1,\}\)\{0,1\}$1[[:space:]]*=[[:space:]]*//p" | tail -n 1)
  case "$value" in
    \"*\"*) value=${value#\"}; value=${value%\"*} ;;
    \'*\'*) value=${value#\'}; value=${value%\'*} ;;
    \#*)    value= ;;
    *)      value=$(printf '%s' "$value" | sed 's/[[:space:]]\{1,\}#.*$//; s/[[:space:]]*$//') ;;
  esac
  printf '%s' "${value:-${2:-}}"
}

required() {
  local value
  value=$(env_value "$1")
  [ -n "$value" ] || die "$1 is not set in $ENV_FILE"
  printf '%s' "$value"
}

# sql_text VALUE prints VALUE as a hex string literal, so no input can break the SQL.
sql_text() {
  printf "_utf8mb4 X'%s'" "$(printf '%s' "$1" | od -An -v -tx1 | tr -d ' \n')"
}

# db runs the SQL on stdin. The password goes through the environment, not the command line.
db() {
  MYSQL_PWD="$DB_PASSWORD" mysql --no-defaults --protocol=TCP --host="$DB_HOST" --port="$DB_PORT" \
    --user="$DB_USER" --connect-timeout="$DB_TIMEOUT" --default-character-set=utf8mb4 \
    --batch --skip-column-names "${TLS_ARGS[@]}" "$DB_NAME"
}

command -v mysql > /dev/null || die "the mysql client is not installed"
command -v node > /dev/null || die "node is not installed"
[ -f "$ENV_FILE" ] || die "$ENV_FILE not found; copy .env.example to .env and fill it in"

DB_HOST=$(env_value DB_HOST localhost)
DB_PORT=$(env_value DB_PORT 3306)
DB_USER=$(required DB_USER)
DB_PASSWORD=$(env_value DB_PASSWORD)
DB_NAME=$(required DB_NAME)
DB_TIMEOUT=$(env_value DB_CONNECT_TIMEOUT_SECONDS 10)
DB_TLS=$(env_value DB_TLS preferred)
ENCRYPTION_KEY=$(required ENCRYPTION_KEY)
CLIENT_ID=$(required MASTER_WALLET_CLIENT_ID)
CLIENT_NAME=$(required MASTER_WALLET_CLIENT_NAME)
USE_CASE=$(required MASTER_WALLET_USE_CASE)
OWNER_EMAIL=$(required MASTER_WALLET_OWNER_EMAIL | tr '[:upper:]' '[:lower:]')

[[ "$OWNER_EMAIL" =~ ^[^[:space:]@\<\>]+@[^[:space:]@\<\>]+$ ]] ||
  die "MASTER_WALLET_OWNER_EMAIL is not a valid email address: $OWNER_EMAIL"

# Same meaning as DB_TLS in the service.
case "$DB_TLS" in
  true)
    # The mysql client does not use the system's trusted certificates unless told to.
    for ca in /etc/ssl/cert.pem /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt; do
      [ -f "$ca" ] && break
    done
    [ -f "$ca" ] || die "DB_TLS=true but no CA bundle was found; install the ca-certificates package"
    TLS_ARGS=(--ssl-mode=VERIFY_IDENTITY --ssl-ca="$ca")
    ;;
  preferred)   TLS_ARGS=(--ssl-mode=PREFERRED) ;;
  skip-verify) TLS_ARGS=(--ssl-mode=REQUIRED) ;;
  false)       TLS_ARGS=(--ssl-mode=DISABLED --get-server-public-key) ;;
  *)           die "DB_TLS must be true, preferred, skip-verify or false, got: $DB_TLS" ;;
esac

echo "Database:    $DB_NAME on $DB_HOST:$DB_PORT"

existing=$(db <<< "SELECT wallet_address FROM client_master_wallet WHERE client_id = $(sql_text "$CLIENT_ID");")
[ -z "$existing" ] || die "client already has a master wallet: $existing"

# The newest balances are used to check the key: a wallet written under another key would
# be unreadable to the services. Several are tried so one damaged row does not block this.
sample=$(db <<< "SELECT wallet_address, total_balance FROM user_wallet
                 WHERE total_balance IS NOT NULL ORDER BY created_on DESC LIMIT 5;")

# Prints "<new address> <encrypted zero balance>". The format must match internal/crypto
# and balanceAAD: base64(nonce || ciphertext || tag), bound to the lowercased address.
wallet=$(ENCRYPTION_KEY="$ENCRYPTION_KEY" node -e '
  const crypto = require("crypto");
  const fail = (message) => { console.error("error: " + message); process.exit(1); };

  const key = Buffer.from(process.env.ENCRYPTION_KEY, "base64");
  if (key.length !== 32 || key.toString("base64") !== process.env.ENCRYPTION_KEY) {
    fail("ENCRYPTION_KEY must be 32 bytes, base64-encoded");
  }
  const aad = (address) => Buffer.from("o2c:balance:" + address.toLowerCase());

  const decrypts = (line) => {
    const [address, balance] = line.split("\t");
    const sealed = Buffer.from(balance, "base64");
    try {
      const d = crypto.createDecipheriv("aes-256-gcm", key, sealed.subarray(0, 12), { authTagLength: 16 });
      d.setAAD(aad(address));
      d.setAuthTag(sealed.subarray(-16));
      d.update(sealed.subarray(12, -16));
      d.final();
      return true;
    } catch {
      return false;
    }
  };
  const sample = require("fs").readFileSync(0, "utf8").split("\n").filter(Boolean);
  if (sample.length > 0 && !sample.some(decrypts)) {
    fail("ENCRYPTION_KEY does not decrypt the existing wallet balances");
  }

  const address = "0x" + crypto.randomBytes(20).toString("hex");
  const nonce = crypto.randomBytes(12);
  const c = crypto.createCipheriv("aes-256-gcm", key, nonce, { authTagLength: 16 });
  c.setAAD(aad(address));
  const sealed = Buffer.concat([nonce, c.update("0.000000000", "utf8"), c.final(), c.getAuthTag()]);
  console.log(address + " " + sealed.toString("base64"));
' <<< "$sample")
address=${wallet% *}
balance=${wallet#* }

# mysql stops at the first error and disconnects, which rolls the transaction back.
# Never the owner's default wallet: coins sent to that person would land here.
db <<SQL
START TRANSACTION;
INSERT INTO user_wallet (wallet_address, user_email, default_wallet, total_balance)
VALUES ($(sql_text "$address"), $(sql_text "$OWNER_EMAIL"), FALSE, $(sql_text "$balance"));
INSERT INTO client_master_wallet (client_id, wallet_address, use_case, client_name)
VALUES ($(sql_text "$CLIENT_ID"), $(sql_text "$address"), $(sql_text "$USE_CASE"), $(sql_text "$CLIENT_NAME"));
COMMIT;
SQL

echo "Client:      $CLIENT_NAME ($CLIENT_ID)"
echo "Owner:       $OWNER_EMAIL"
echo "Wallet:      $address"
echo "Balance:     0 (fund it with a transfer before the client pays out)"

# Create a master wallet

Run `scripts/create_master_wallet.sh` once per API client and environment. It creates an empty
wallet, links the client to it in `client_master_wallet`, and prints the wallet address. The
script works on its own, so it can be sent to whoever has access to the database without the
rest of this repository.

## Request details

The person who asks for the wallet fills this in, one table per environment.

| Setting | Value | What it is |
| --- | --- | --- |
| Environment | | For example Stage or Production |
| `MASTER_WALLET_CLIENT_ID` | | The client's OAuth client ID (the `sub` claim of its token) in this environment |
| `MASTER_WALLET_CLIENT_NAME` | | Readable name of the app |
| `MASTER_WALLET_USE_CASE` | | What the app uses the wallet for |
| `MASTER_WALLET_OWNER_EMAIL` | | Owner of the wallet, who can spend from it in the WSO2 Wallet app |

For the owner, use a team mailbox or someone who already has a wallet. The initial coin grant
only goes to a person's first wallet, and this one would count as it.

## Before you start

- **Machine:** macOS or Linux with bash, and network access to the wallet database.
- **Tools:** the MySQL 8 client (`mysql`, not the MariaDB one) and Node.js.
- **Database user:** `SELECT` and `INSERT` on `user_wallet` and `client_master_wallet`.
- **Encryption key:** the `ENCRYPTION_KEY` that this service and the wallet backend already use
  in the environment. Never generate a new one.

Take the database password and the encryption key from the environment's own configuration. Do
not send them over chat or email.

## Steps

1. Save `create_master_wallet.sh` in an empty folder and open a terminal there.
2. Create an env file that only you can read:

   ```bash
   touch master-wallet.env
   chmod 600 master-wallet.env
   ```

3. Put these settings in `master-wallet.env`. Keep the single quotes around the password.

   ```bash
   DB_HOST=
   DB_PORT=3306
   DB_USER=
   DB_PASSWORD=''
   DB_NAME=
   # Use the same DB_TLS value as transaction-service.
   DB_TLS=true
   ENCRYPTION_KEY=
   MASTER_WALLET_CLIENT_ID=
   MASTER_WALLET_CLIENT_NAME=
   MASTER_WALLET_USE_CASE=
   MASTER_WALLET_OWNER_EMAIL=
   ```

4. Check that `DB_HOST` and `DB_NAME` point at the right environment. The script does not ask for
   confirmation.
5. Run the script:

   ```bash
   bash create_master_wallet.sh master-wallet.env
   ```

6. Check that the output looks like this:

   ```text
   Database:    <database> on <host>:<port>
   Client:      <client name> (<client ID>)
   Owner:       <owner email>
   Wallet:      0x<40 characters>
   Balance:     0 (fund it with a transfer before the client pays out)
   ```

7. Send the `Wallet` address to the person who asked for it. It is not a secret.
8. Delete the env file, because it holds the database password and the encryption key:

   ```bash
   rm master-wallet.env
   ```

The wallet starts empty. Whoever asked for it arranges the funding, with a transfer to its address,
and sets the address in the app's configuration if the app needs it.

## If it stops

When the script reports one of these errors, it has written nothing.

| Message | What to do |
| --- | --- |
| `client already has a master wallet: 0x…` | Do not retry. Send that address to the person who asked |
| `ENCRYPTION_KEY does not decrypt the existing wallet balances` | The key belongs to another environment. Use this environment's key |
| `<setting> is not set` | Fill in that setting in `master-wallet.env` |
| `Table '…' doesn't exist` | Check `DB_NAME`. If it is right, apply `resources/schema.sql` first |
| `Can't connect to MySQL server` | Check `DB_HOST`, `DB_PORT` and network access |
| `certificate verify failed` | Check `DB_TLS` against the value transaction-service uses |
| `DB_TLS=true but no CA bundle was found` | Install the `ca-certificates` package, then run it again |

For any other error, or if the connection drops while it runs, check `client_master_wallet` for
the client ID before you retry.

## For maintainers

`user_wallet` belongs to the WSO2 Wallet app and is defined in
`apps/wso2-wallet/backend/resources/schema.sql`, not in this service's `resources/schema.sql`.
The script writes its `wallet_address`, `user_email`, `default_wallet` and `total_balance`
columns, so a change to those columns there needs the same change here.

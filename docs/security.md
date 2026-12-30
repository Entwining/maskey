# What Maskey protects, and what it does not

With `mk run`, you can give a tool credentials without putting them in prompts or project files. It masks exact matches for ordinary credentials in the command's stdout and stderr. The command still receives ordinary credentials and can do anything with them. Masking does not catch a value the command encodes or transforms, writes to a file, or sends over the network. A terminal program that inserts line breaks or styling within a value can also show it unmasked. Use commands you trust, and wrap the tool that needs the credential rather than a whole coding agent, whose own logs `mk` cannot mask.

For an SSH Key entry, `mk run` reads the private key into its own process and gives the command a public key and an agent that can sign with the private key. During the run the command can request any signature, for any host or purpose, without further approval. The private key remains in the entry's store and is not hardware-bound. The window can reveal, copy, or edit it, and granting Program access lets `mk get` return it.

Maskey reaches iCloud Keychain through Apple's `/usr/bin/python3`. Another program running as you under that interpreter can access the same items if it can reach the Keychain, bypassing Maskey's program access checks and activity record. A program running as you can also alter the record if it can write to the record's directory. Keychain items remain accessible after this Mac's first unlock since startup, so unattended jobs can use them while the screen is locked.

Ask before use checks programs that go through `mk`. The default answer allows one request. You can let the same programs use the same entries with the same command and folder again for 10 minutes. Maskey compares executable paths, so a different binary or script at the same path can still match. It cannot see what the command does with the value. Another program with its own access to the Keychain or Bitwarden can read the value directly. A writer can clear the setting.

When changing a switch, Maskey checks the iCloud item's creation date against the listing and both its creation and modification dates against the last read. Items with identical timestamps can be indistinguishable. Maskey serializes switch changes on this Mac. Changes on different Macs can still race before Keychain syncs. Check both switches after concurrent edits.

## Env files

A value `mk env set` writes into an env file is plaintext on disk, which any program that can read the file can obtain. Git ignoring the file only keeps it out of commits. Backups of the file's previous bytes are plaintext too, kept under `~/Library/Caches/io.github.entwining.maskey/env` until `mk env clean` removes them or a later `mk env` write, undo, or clean finds them older than 7 days. `mk run --mask-env` masks what the file held when the command started, except values shorter than 8 bytes and URLs that are only a scheme, host, and port; like all masking, it misses encoded values. The command does not start for a YAML file that `mk` does not read or that SOPS encrypted, since its values would not all be masked. `mk env list` shows a URL's scheme, host, and port.

## Bitwarden stores

A Bitwarden access token has its machine account's permissions, which can extend to several projects. Limit the account to the project you intend to share. Selecting a project in Maskey limits the store, while Bitwarden enforces the account's permissions. Maskey keeps the token in a non-syncing Keychain item on this Mac and uses it from the Maskey service. The service encrypts entry names, values, and notes with the organization key before sending them to Bitwarden.

For offline reads, the service saves only the project's Maskey entries in `~/Library/Application Support/io.github.entwining.maskey/stores`. It seals them with the organization key and uses the store's access token to unlock the copy of that key saved with them. The snapshot has no offline expiration. Until a successful refresh, a Mac can still read a deleted entry, honor a revoked grant or use an entry without a newly required confirmation. A network failure, rate limit, or server error can leave an older copy in use even after connectivity returns. A refresh that reports invalid credentials, denied access, or a missing project makes the service discard that copy.

Bitwarden stores Program access and Ask before use in the secret's key. A project writer can grant access or disable confirmation without authenticating on your Mac. A project reader can read the value directly regardless of either setting. Removing the store in Maskey removes its token and saved copy from this Mac.

## Sandboxed agents

Bitwarden entry operations, including offline reads, `mk grant` and `mk revoke`, and every use of an entry that asks before use require the per-user Maskey service. A sandbox can also use it for iCloud when direct Keychain access is blocked. Allow its Unix socket in the sandbox's network permissions.

```text
~/Library/Application Support/io.github.entwining.maskey/service.sock
```

`mk` reads which stores this Mac has from `stores.json` beside the socket. Where a sandbox keeps it from reading that file, the service reads it for `mk` over the socket, so the sandbox needs no read permission for it. If neither path can read the configuration, `--store icloud` can still select iCloud explicitly.

For ordinary iCloud entry operations, `mk` tries the Keychain directly where allowed. When it cannot write the activity record, it asks the service to perform and record those operations first. If the service is unavailable, direct iCloud access can still succeed, with a warning if the operation could not be recorded. Keep `~/Library/Logs/io.github.entwining.maskey` outside the sandbox's writable paths so sandboxed processes cannot rewrite or delete the record.

Both peers verify the user ID and signed Maskey build before exchanging a request or value. The command and the masking of its output stay in the caller's sandbox. So do `mk env`'s reads and writes: it writes a copy beside the file it changes, then renames it over the file, and saves backups under `~/Library/Caches/io.github.entwining.maskey`, so a sandbox needs to let it write both.

For SSH Key entries, `mk run` creates a separate agent socket in a private directory under the system temporary directory, which you can set with `TMPDIR`. The sandbox must allow `mk` to create a Unix socket there and the command to connect to it. The socket lasts only for the run.

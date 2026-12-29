# Yana WhatsApp connector

This standalone connector links WhatsApp accounts through a private MCP listener.
It is an independent project and is not affiliated with WhatsApp or Meta.

The host enforces permissions for sending messages, replying and sending read
receipts. The connector does not prompt again. Keep its listener private:
a client with a valid account bearer can invoke these tools directly.

## Stored data

Each linked account has its own directory with its messages and device keys.

- Removing an account deletes its messages at once. The keys are deleted when
  WhatsApp confirms the unlink. If WhatsApp has restricted the account, the
  keys are deleted without that confirmation: also remove the linked device on
  the phone.
- Signing out on the phone keeps the messages, so the same account can
  reconnect and keep its history. Remove the account to delete them.
- After a restriction the connector never reconnects by itself. The owner can
  reconnect when it has ended.

## License

Copyright 2026 Yana WhatsApp connector contributors.

The original code in this repository is free software: you can redistribute it
and/or modify it under the terms of the GNU General Public License, version 3
only, as published by the Free Software Foundation (`GPL-3.0-only`).

This program is distributed in the hope that it will be useful, but WITHOUT
ANY WARRANTY; without even the implied warranty of MERCHANTABILITY or FITNESS
FOR A PARTICULAR PURPOSE. See [LICENSE](LICENSE) for the full terms.

This grant covers the standalone connector, including its audio helper.
The separately distributed Yana host has its own license. Third-party code
retains its applicable licenses and notices. See [NOTICE](NOTICE) and
[THIRD_PARTY_NOTICES.txt](THIRD_PARTY_NOTICES.txt).

## Building and relinking

Build the image from this directory with `docker build -t yana-whatsapp:local .`.
The [Dockerfile](Dockerfile), `go.mod` and `go.sum` specify the build inputs.
Use a fresh, private data directory for testing. Never include account data,
tokens or recordings in source archives.

The static audio helper uses GNU libc. To relink it, use the build stage's
compiler with the desired compatible libc development files and static
archives installed, then run:

```sh
gcc -O2 -Wall -Werror -static -o prepare-audio media/prepare.c
```

Rebuild the image with the modified build stage to install the replacement.
The helper invokes the Debian FFmpeg executable as a separate process.

## Distribution

When distributing a binary image, provide free access alongside it to the
matching source bundle for that image digest. Include the connector source,
build scripts, exact Go dependencies, helper relink materials and applicable
Debian source packages with patches. Verify source availability and the
rebuild before publication. Keep the accompanying notices with the image.

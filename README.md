# WhatsApp for Yana

Ask your [Yana](https://yana-assistants.com) assistant about your WhatsApp
messages, and let it reply when you approve.

- **See and search messages** that arrive after you connect, with names and
  pictures.
- **Read voice notes as text**, if your Yana admin has set up dictation.
- **Send messages** to a person or group by name. Yana asks you first, unless
  you choose Always allow.

[Yana website](https://yana-assistants.com) ·
[Yana on GitHub](https://github.com/mrahmadt/yana)

**This is an unofficial integration.** It is not affiliated with WhatsApp or
Meta. WhatsApp warns against unofficial clients: using one may restrict your
account temporarily or permanently. You use it at your own risk.

## What you can ask

Catch up:

- "Show me my WhatsApp messages from today."
- "What did I miss in the Family group since this morning?"
- "Which messages from the last 24 hours still need an answer from me?"
- "What did Sara say in her last voice note?"

Find something:

- "Find the message where Omar sent the address."
- "When is the school trip? It was in the parents' group."

Reply:

- "Send 'I'm on my way' to Sara."
- "Suggest a polite reply to Omar's last message, and send it when I agree."

Let it run by itself, as a routine in Yana:

- "Every day at 8 in the morning, give me a summary of the new WhatsApp messages
  I received in the past 24 hours."
- "Every evening, list the WhatsApp messages that asked me a question and that I
  have not answered."
- "Every Thursday, collect the plans and dates that were mentioned in the Family
  group this week."

A routine waits for your approval to read WhatsApp, unless you choose Always
allow for the reading tools. Your assistant sees only messages that arrived
after you connected the account.

## Install

1. In Yana, open Plugins and choose WhatsApp.
2. Connect an account: Yana shows a QR code.
3. On your phone, open WhatsApp, then Linked devices, and scan the code.

Yana downloads and runs the plugin itself. It works on Linux servers with an
x86-64 processor.

# For developers

This repository is the connector: a standalone MCP server that Yana runs in a
container. Other MCP hosts can run it too.

## Permissions

The connector links WhatsApp accounts through a private MCP listener.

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

## Names

- A name from the owner's address book is shown as it is saved there.
- A name with "~" in front is the one that the person chose for themselves.
  Anyone can choose any name, so it does not prove who the person is.
- Without a name, the phone number is shown when WhatsApp gives it.

`status` says whether the address book has arrived (`address_book`: `synced`,
`pending` or `failed`, with the kind of failure in `address_book_problem`).
The connector asks for it after each connection, and once more five minutes
after a failure.

## Tools

- Reading: `status`, `contacts`, `groups`, `recent_messages`, `chat_history`,
  `search_messages`, `message_context` and `attachment`.
- `find_chat` finds a person or group by name or phone number. It lists exact
  matches apart from similar ones.
- `show_messages` shows messages to the person as a card (an MCP Apps view):
  of a chat, with some words, since a time, or the most recent ones.
  Hosts without views get the same messages as text. The card's page loads
  nothing from the network.
- `send_text` sends a text. Its `to` must be who the chat ID belongs to, as
  `find_chat` gives it: "Sara (+966500000000)", or a group's name. Otherwise
  nothing is sent. The host's approval so shows who gets the text.
- `mark_read` sends a read receipt.

## What is contacted

Only WhatsApp: its message service (`web.whatsapp.com`), and its media servers
(`*.whatsapp.net`) for attachments, voice notes and profile pictures.

- The list of joined groups is asked for when it is needed, and then kept in
  memory for ten minutes.
- A card looks up at most ten small profile pictures. They are kept in memory
  for a day and are never written to disk. Only the card gets them, not the
  assistant.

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

## Source of a release

Each [release](https://github.com/mrahmadt/yana-whatsapp/releases) names its
image by digest and has the matching source bundle as a free download: the
connector's source, its Go modules, the materials to relink the audio helper,
and the sources of the Debian packages in the image, with build instructions.
If you distribute the image, provide that bundle with it and keep its notices.

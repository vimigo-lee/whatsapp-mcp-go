# WhatsApp‑MCP (Go Edition)

A lightweight, WhatsApp MCP server and bridge — rewritten entirely in Go for simplicity, portability, and real‑world automation workflows.

This project is a re‑imagining of the original **[whatsapp-mcp](https://github.com/lharries/whatsapp-mcp)** by **lharries**, who created the first WhatsApp MCP bridge using a Python MCP server and a Go WhatsApp client powered by **WhatsMeow**. Their work demonstrated how Claude Desktop could interact with WhatsApp through the MCP protocol, and this project would not exist without that foundation.

Start `whatsapp-bridge` -> then run `whatsapp-mcp-server` in your preferred mode (STDIO or HTTP).

<table>
  <tr>
    <td align="center">
      <img src="./screenshots/connector_claude.png" width="320" />
    </td>
    <td align="center">
      <img src="./screenshots/chat_example.png" width="320" />
    </td>
  </tr>
  <tr>
    <td align="center">
      <img src="./screenshots/n8n_demo.png" width="320" />
    </td>
    <td></td>
  </tr>
</table>

## Installation

### Prerequisites

- Go
- Anthropic Claude Desktop app (or Cursor) or `n8n` workflow
- FFmpeg (_optional_) - Only needed for audio messages. If you want to send audio files as playable WhatsApp voice messages, they must be in `.ogg` Opus format. With FFmpeg installed, the MCP server will automatically convert non-Opus audio files. Without FFmpeg, you can still send raw audio files using the `send_media` tool.

### Steps
1. **Clone this repository**

   ```bash
   git clone https://github.com/iamatulsingh/whatsapp-mcp-go.git
   cd whatsapp-mcp-go
   ```

2. **Run the WhatsApp bridge**
   Navigate to the whatsapp-bridge directory and run the Go application:

   ```bash
   cd whatsapp-bridge
   go run main.go
   ```

   The first time you run it, you will be prompted to scan a QR code. Scan the QR code with your WhatsApp mobile app to authenticate.
   After approximately 20 days, you will might need to re-authenticate.

   3. **Connect to the MCP server**
       ```bash
       cd whatsapp-mcp-server
       go build -o whatsapp-mcp
       ```
      Copy the below json with the appropriate {{PROJECT_BASE_PATH}} value:
      ```json
      {
           "mcpServers": {
               "whatsapp-mcp": {
                  "command": "{{PROJECT_BASE_PATH}}/whatsapp-mcp-server/whatsapp-mcp",
                  "env": {
                       "WHATSAPP_API_KEY": "c3VwZXItbG9uZy1yYW5kb20tc3RyaW5nLW1pbmltdW0tb2YtNjQtY2hhcmFjdGVycy15b3UtbmVlZC10by1wYXN0ZS1oZXJl"
                  }
               }
           },
           "preferences": {
               "sidebarMode": "chat",
               "coworkScheduledTasksEnabled": false
           }
       }
      ```

      For **Claude**, save this as `claude_desktop_config.json` in your Claude Desktop configuration directory at:

      ```
      ~/Library/Application Support/Claude/claude_desktop_config.json
      ```

      For **Cursor**, save this as `mcp.json` in your Cursor configuration directory at:

      ```
      ~/.cursor/mcp.json
      ```

### Windows Compatibility

If you're running this project on Windows, be aware that `go-sqlite3` requires **CGO to be enabled** in order to compile and work properly. By default, **CGO is disabled on Windows**, so you need to explicitly enable it and have a C compiler installed.

#### Steps to get it working:

1. **Install a C compiler**  
   We recommend using [MSYS2](https://www.msys2.org/) to install a C compiler for Windows. After installing MSYS2, make sure to add the `ucrt64\bin` folder to your `PATH`.  
   → A step-by-step guide is available [here](https://code.visualstudio.com/docs/cpp/config-mingw).

   > **PATH order matters.** Many Windows dev tools bundle their own (often older) MinGW runtime DLLs — Git for Windows, Laragon, XAMPP, Strawberry Perl, etc. If any of them appear in `PATH` before `C:\msys64\ucrt64\bin`, their stale `libgmp-10.dll` / `libzstd.dll` / `zlib1.dll` / `libwinpthread-1.dll` shadow the MSYS2 copies and gcc's internal `cc1.exe` crashes with `STATUS_ENTRYPOINT_NOT_FOUND` (0xC0000139). The only symptom is a **silent** `cgo.exe: exit status 2` with no compiler error text. If you hit that, put MSYS2 first for the build:
   >
   > ```powershell
   > $env:PATH = "C:\msys64\ucrt64\bin;$env:PATH"
   > ```

2. **Enable CGO and run the app**

   ```bash
   cd whatsapp-bridge
   go env -w CGO_ENABLED=1
   go run main.go # or use this to enabled webhook and http streaming, `WEBHOOK_URL=http://localhost:5777/sse IS_HTTP=true go run main.go`
   ```

### Or run everything in Docker

The repo ships a `docker-compose.yaml` at the root that brings up three
services: `postgres`, `wa-bridge`, and `wa-mcp`. The MCP server is
started in **HTTP mode** (port 5777) because that is the only mode that
fits a long-running container — see "MCP server: stdio vs HTTP" below
for when to use each.

```bash
# 1. Set the five required vars (in .env at repo root, or in your shell)
cat > .env <<EOF
WHATSAPP_API_KEY=$(openssl rand -base64 48)
WHATSAPP_JWT_SECRET=$(openssl rand -base64 48)
MCP_HTTP_TOKEN=$(openssl rand -base64 48)
POSTGRES_USER=whatsapp
POSTGRES_PASS=$(openssl rand -base64 24)
EOF

# 2. Bring it all up
docker compose up
```

Once running:
- Bridge REST API: `http://localhost:8080/api/...` (after `/auth/login`)
- MCP HTTP endpoint: `http://localhost:5777` (send `Authorization: Bearer <MCP_HTTP_TOKEN>`)

### MCP server: stdio vs HTTP

The MCP server has two run modes selected by `IS_HTTP`:

| Mode | When to use | How to launch |
| --- | --- | --- |
| **stdio** (`IS_HTTP=false`, default) | Claude Desktop, Cursor, or any host that spawns the MCP server as a child process | `go build` a local binary; reference it from `claude_desktop_config.json` / `mcp.json` (see below) |
| **HTTP** (`IS_HTTP=true`) | n8n, web automation, or any client connecting over the network | `docker compose up` — the `wa-mcp` service runs in HTTP mode by default, listening on `:5777` |

The server holds your bridge credential, so anyone who reaches the HTTP port
can read and send as your WhatsApp. Any client on another machine, or in
another container, needs `MCP_HTTP_TOKEN` (at least 32 characters) set on
the server, and every request must then carry `Authorization: Bearer
<MCP_HTTP_TOKEN>`. Without a token the server answers only loopback clients
(127.0.0.1, ::1) on the same host and refuses everything else, private
addresses included: Docker port forwarding and reverse proxies make every
client look like it comes from a private address, so that address proves
nothing. The bundled `docker-compose.yaml` therefore refuses to start
`wa-mcp` until `MCP_HTTP_TOKEN` is set.

Stdio mode is **not** appropriate for the Docker image — Claude Desktop
does not natively `docker run` to spawn an MCP child. Build a local
binary instead.

## Authentication

The HTTP API is protected by a two-step **API key → JWT** flow.

1. Send your static API key to `/auth/login` once. The bridge returns a 45-minute JWT.
2. Use the JWT as `Authorization: Bearer <jwt>` on every `/api/...` call.

### Step 1: Get a JWT

```bash
curl -X POST \
  -H "Authorization: Bearer $WHATSAPP_API_KEY" \
  http://localhost:8080/auth/login
# {"token":"eyJhbGciOiJIUzI1NiIs..."}
```

### Step 2: Call the API

```bash
TOKEN=eyJhbGciOiJIUzI1NiIs...
curl -H "Authorization: Bearer $TOKEN" http://localhost:8080/api/chats
```

The MCP server does this automatically: configure `WHATSAPP_API_KEY` and it
fetches/refreshes JWTs as needed.

### Rate limiting

`/auth/login` is rate-limited per client IP (default: 5 attempts / minute).
Override with `AUTH_LOGIN_RATE=<count>/<window>` (e.g. `10/30s`). Behind a
reverse proxy, terminate rate limiting upstream — the bridge currently uses
`r.RemoteAddr` and does not consult `X-Forwarded-For`.

## Architecture Overview

This application consists of two main components:

1. **WhatsApp Bridge** (`whatsapp-bridge/`): A Go application that connects to WhatsApp's web API, handles authentication via QR code, and stores message history in SQLite. It serves as the bridge between WhatsApp and the MCP server.

2. **MCP Server** (`whatsapp-mcp-server/`): A Go implemention of the Model Context Protocol (MCP), which provides standardized tools for Claude to interact with WhatsApp data and send/receive messages.

### Data Storage

- All message history is stored in `postgres` by default and you'll need to create a database name `whatsapp` OR a SQLite database within the `whatsapp-bridge/store/` directory
- The database maintains tables for chats and messages
- Messages are indexed for efficient searching and retrieval

### MCP Tools

Claude can access the following tools to interact with WhatsApp:

**Reading**

- **search_contacts**: Search for contacts by name or phone number
- **list_messages**: Retrieve messages with optional filters and context
- **get_message_context**: Retrieve context around a specific message
- **list_chats**: List available chats with metadata
- **get_chat**: Get information about a specific chat
- **get_direct_chat_by_contact**: Find a direct chat with a specific contact
- **get_contact_chats**: List all chats involving a specific contact
- **get_last_interaction**: Get the most recent message with a contact
- **mark_read**: Mark a chat as read, clearing its unread badge on the phone too

**Sending and editing**

- **send_message**: Send a WhatsApp message to a specified phone number or group JID
  - `schedule_at` (experimental): send it as a native WhatsApp scheduled message, delivered by WhatsApp's server at that time even if the bridge is offline. Text only, 10 minutes to 14 days ahead, at most 30 pending per chat; the phone lists it under Scheduled messages. See [docs/scheduled-messages-re.md](docs/scheduled-messages-re.md)
- **list_scheduled_messages** (experimental): List scheduled messages still waiting (or posted / cancelled)
- **cancel_scheduled_message** (experimental): Cancel a scheduled message before its time
- **edit_message**: Edit the text of a message you sent (WhatsApp allows about 15 minutes, text only)
- **delete_message**: Delete a message you sent, for everyone in the chat (WhatsApp allows about 2 days; cannot be undone)
- **send_contact**: Share a contact card (vCard); the recipient gets a Message button that opens a chat with that number
- **send_event**: Send an event invitation (name, start/end time, place, call link) that people answer with Going / Maybe / Not going. Needs a whatsmeow whose `getTypeFromMessage` returns `"event"` for `EventMessage` (the vimigo builds patch this in); stock whatsmeow sends it as `"text"` and WhatsApp rejects it with error 479
- **edit_event**: Change an event this number sent (name, times, place, call link, description); only the fields passed change. Sent as WhatsApp's encrypted event edit, which needs the same whatsmeow `"event"` stanza patch, extended to event-edit `SecretEncryptedMessage`s
- **cancel_event**: Cancel an event this number sent; the card stays in the chat marked cancelled
- **respond_event**: Answer an event from this number (going / maybe / not going, extra guests); sent as WhatsApp's encrypted RSVP, which needs the same `"event"` stanza patch
- **get_event_responses**: List the RSVPs to an event with counts and extra guests; `list_messages` also shows them under the event

**Media**

- **send_media**: Send an image, video, document, GIF or sticker to a specified recipient, with an optional caption. `view_once: true` sends a photo or video as view-once
- **upload_media**: Upload a file to temporary storage and get a short-lived URL for `send_media` (for remote servers that cannot read the caller's disk; local files go straight to `send_media`)
- **send_audio_message**: Send an audio file as a WhatsApp voice message (requires the file to be an .ogg opus file or ffmpeg must be installed). `view_once: true` sends it as a play-once voice note
- **download_media**: Download media from a WhatsApp message and get the local file path

**Account**

- **get_login_status**: Check whether the bridge is connected and logged in to WhatsApp. Returns `{connected, logged_in, pairing_required}`.
- **get_pairing_qr**: Fetch the WhatsApp pairing QR as a PNG image. Returns image content when pairing is required, or a text message when the bridge is already logged in. Useful for completing the initial device-link flow from inside an MCP-aware UI instead of from the terminal.

**Groups**

- **create_group**: Create a group with a name and initial participants; this number becomes the owner
- **list_groups**: List every group this number is in, with JID, name and participants
- **add_group_participants**: Add participants to a group; reports per person, with `needs_invite` when their privacy settings block direct adds
- **share_group_history**: Share a group's recent text messages (last 14 days, at most 100) with members who were just added, like WhatsApp's "send recent messages" (admin; bridge built with `-tags grouphistory`)
- **remove_group_participants**: Remove participants from a group (admin)
- **promote_group_admins**: Make participants admins (admin)
- **demote_group_admins**: Demote admins back to regular members (admin)
- **set_group_name**: Change a group's name, max 25 characters (admin if the group is locked)
- **set_group_topic**: Change a group's topic/description (admin if the group is locked)
- **get_group_invite_link**: Get a group's invite link; `reset=true` revokes it and makes a new one (admin)
- **list_group_join_requests**: List people waiting for admin approval to join a group (admin)
- **approve_group_join_requests**: Approve people waiting to join a group; reports per person (admin)
- **leave_group**: Leave a group

### Media Handling Features

The MCP server supports both sending and receiving various media types:

#### Media Sending

You can send various media types to your WhatsApp contacts:

- **Images, Videos, Documents**: Use the `send_media` tool to share any supported media type.
- **Voice Messages**: Use the `send_audio_message` tool to send audio files as playable WhatsApp voice messages.
  - For optimal compatibility, audio files should be in `.ogg` Opus format.
  - With FFmpeg installed, the system will automatically convert other audio formats (MP3, WAV, etc.) to the required format.
  - Without FFmpeg, you can still send raw audio files using the `send_media` tool, but they won't appear as playable voice messages.
- **View once**: pass `view_once: true` to `send_media` (photos and videos) or `send_audio_message` (voice notes) to send them as view-once; the recipient can open them once. The bridge's `/api/send` takes the same `view_once` field.
  - Photos and videos are sent wrapped in `ViewOnceMessageV2`, voice notes in `ViewOnceMessageV2Extension`, each with the media's own `viewOnce` flag set and a `<meta view_once="true"/>` stanza child, which is how WhatsApp's clients send them.
  - Documents, stickers, GIFs (`send_as: gif` or a `.gif` file) and text are refused.
  - The sent message is stored with a `[view once]` prefix (before any caption), so `list_messages` shows it as view-once.
  - Incoming view-once messages cannot be read by the bridge: WhatsApp does not give linked devices the keys for them, so they never reach the store.

#### Media Downloading

By default, just the metadata of the media is stored in the local database. The message will indicate that media was sent. To access this media you need to use the download_media tool which takes the `message_id` and `chat_jid` (which are shown when printing messages containing the meda), this downloads the media and then returns the file path which can be then opened or passed to another tool.


## Technical Details

1. Claude sends requests to the MCP server
2. The MCP server queries the Go bridge for WhatsApp data or directly to the SQLite database
3. The Bridge accesses the WhatsApp API and keeps the SQLite or Postgres database up to date
4. Data flows back through the chain to Claude
5. When sending messages, the request flows from Claude through the MCP server to the bridge and to WhatsApp

### Authentication Issues

- **QR Code Not Displaying**: If the QR code doesn't appear, try restarting the authentication script. If issues persist, check if your terminal supports displaying QR codes.
- **WhatsApp Already Logged In**: If your session is already active, the Go bridge will automatically reconnect without showing a QR code.
- **Device Limit Reached**: WhatsApp limits the number of linked devices. If you reach this limit, you'll need to remove an existing device from WhatsApp on your phone (Settings > Linked Devices).
- **No Messages Loading**: After initial authentication, it can take several minutes for your message history to load, especially if you have many chats.
- **WhatsApp Out of Sync**: If your WhatsApp messages get out of sync with the bridge, stop the bridge, delete both databases together with their `-wal` and `-shm` files (`whatsapp-bridge/store/messages.db*` and `whatsapp-bridge/store/whatsapp.db*`), and restart the bridge to re-authenticate. A leftover `-wal` file next to a new database can bring old rows back or corrupt it.

This fork takes the core idea and rebuilds it with a different philosophy:  
**one language, one binary, clean architecture, and flexible deployment.**

---

## Why This Project Exists

The original project is excellent, but it was designed specifically for **Claude Desktop**, and its architecture had a few constraints that made extending or deploying it more difficult. This fork was created to solve those pain points.

* ***Single Language: Everything in Go**
The original design split responsibilities: This dramatically simplifies development and distribution.

* **Clean Architecture: No Mixed Database Logic** 
Moving all database logic into the bridge

* **SQLite or PostgreSQL — Your Choice**
The original project only supported SQLite.

* **Two Communication Modes: STDIO + HTTP** The original project was built only for Claude Desktop (STDIO MCP). This makes the project usable far beyond Claude Desktop.

* **Docker Support** This makes deployment trivial on:
- servers  
- containers  
- orchestrators  
- local development  

---

## Features

- Full WhatsApp client using **WhatsMeow**
- Pure Go MCP server
- Clean API boundary between MCP and bridge
- SQLite or PostgreSQL support
- STDIO + HTTP modes
- Lightweight Docker image
- Easy deployment with Docker Compose
- No Python dependencies
- No mixed database logic
- Production‑ready architecture

---

## Credits

This project stands on the shoulders of two major contributors:

### **Original Author: lharries**
The initial idea, architecture, and implementation of WhatsApp‑MCP came from  
**https://github.com/lharries/whatsapp-mcp**

Their work demonstrated how MCP could be used to bridge WhatsApp and Claude Desktop.  
This fork would not exist without their project.

### **WhatsMeow**
The WhatsApp client functionality is powered by the incredible Go library:  
**https://github.com/tulir/whatsmeow**

Without WhatsMeow, none of this would be possible.

---

## Why You Might Use This Fork

Choose this version if you want:

- a cleaner architecture  
- a single‑language codebase  
- a portable binary  
- Docker support  
- PostgreSQL support  
- HTTP support for automation workflows  
- a more maintainable and extensible project  

The goal is not to replace the original project but to offer an alternative that fits different needs — especially for developers who prefer Go or want to deploy MCP‑based WhatsApp automation in production environments.


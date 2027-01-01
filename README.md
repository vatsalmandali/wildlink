# Wild Link

Wild Link is an office messenger and file-transfer app for Windows and Mac computers on the same network (Wi-Fi or LAN cable). There's no server, no internet and no accounts. One computer, the admin's, publishes updates, and every other computer installs them silently.

## What it does

- **Chat** with everyone at once or one person privately, with stickers, GIFs and message deletion (for me / for everyone).
- **Forwarding**: choose Forward on a message (••• or right-click) and pick one or more chats. Text and built-in stickers are sent as they are; a photo, video, GIF or file is sent again from where it already is on your computer, with no extra copy, so it must still be there. The copy is marked Forwarded, and people who are offline get it when they are back.
- **Chat order**: Everyone is first, then people who are online and people who are offline; inside each group the chat with the newest message is at the top, and people you have no messages with follow by name.
- **One window**: opening Wild Link again (Start menu, shortcut, tray icon) brings the window that is already open to the front, restored if it was minimised, instead of starting another. After an update the notice lists only what is new since the version you had.
- **Dropping files**: drag files from a folder into an open chat, or onto a person (or Everyone) in the list of chats, to send them there; dropping on the list also opens that chat. The progress bar of a transfer shows only in the chat it belongs to, and that chat's row in the list shows "Receiving 33% · name" while it runs.
- **Seen and unread**: under your newest message to one person it says Delivered, then Seen with the time once they have had the chat open in front of them. Everyone has no receipts, and a message to someone on a version before 4.1.9 stays at Delivered. Unread counts are kept by the app, not the window, so they survive closing it or restarting. On Windows the taskbar icon carries the number of unread messages as a red badge; on a Mac the Dock icon does.
- **No chat open**: the window opens on the list of chats with none selected, and Esc leaves the chat you are in (it closes an open menu, picker or files panel first). A half-typed message is kept for when you come back. After an update reloads the window, it returns to the chat that was open.
- **Clear chat**: ••• at the top of a chat (or a right-click on it in the list) empties that whole conversation on this computer only. The messages are taken out of the saved history file as well, other people keep their copy, and received files stay in the WildLink Files folder. A message still waiting for someone who is offline stays until it is delivered.
- **Reactions and emoji**: point at a message (or right-click it) and pick an emoji; everyone in that chat sees it under the message, and picking the same one again takes it back. One reaction per person per message. A full emoji picker with search sits beside stickers and GIFs. On Windows the emoji are drawn with a bundled glossy emoji font (Google's Noto), close to the look of a Mac, which uses Apple's own.
- **GIF search for everyone**: nobody needs a GIPHY key. Every copy asks the landing page, which keeps the one key (see "GIF search" below).
- **Nobody has to be online**: a message or file for someone whose Wild Link is closed waits on the sender's computer (`outbox.json`) and is delivered by itself, in order, as soon as that person is heard on the network again, including after the sender restarts. It shows "Will be delivered when … is online" until then, and is given up on after 30 days.
- **Profiles**: each person sets a name, a photo and a status line ("3D team · in a meeting").
- **Big files, fast**: photos, videos and documents of any size go straight from one computer to the other. Files are split into 4 MB pieces sent over several connections at once. Each piece is checksummed, and a transfer that's cut off resumes where it stopped. Files picked with the + button (Windows) are sent from where they are, with no copy and no wait. Dropped files start sending while they're still being copied in. Each transfer shows speed and time left, and can be cancelled; a cancelled transfer clears on both computers.
- **Automatic updates, in the office and out of it**: publish once and every computer with Wild Link updates itself, with nobody clicking anything. Afterwards each person gets a system notification and a short "what's new" note in the app.
- **Admin screen**: lists every computer that's switched on, which Wild Link version it runs, and installs Wild Link on the ones that don't have it.

## Setting up an office

1. **Admin computer.** Install Wild Link, then *Settings → Admin → Load admin key…* and choose `WildLink-Admin.key`. An **Admin** button (a shield) appears at the top of the sidebar, next to Settings. Keep a backup of the key file somewhere safe: whoever has it can push software to every computer, and without it you can't publish updates.
2. **Publish.** *Admin → Publish from file…* and pick `WildLink-X.Y.Z-update.zip`, or click *Check GitHub for updates*.
3. **Every other computer.** It needs Wild Link once. Either:
   - open the **install link** shown on the Admin screen (`http://<admin-ip>:47821/get`) on that computer and click *Download*, or
   - from the admin PC, click **Install** next to it in the list and enter that PC's administrator username and password. This is Windows to Windows only. It works on company-domain PCs and on PCs where remote admin is allowed. Otherwise Windows refuses and the screen tells you to use the link.

After that first install, nobody touches those computers again: every version you publish installs itself.

## How updates work

- The admin's Wild Link signs a small manifest (version plus SHA-256 of each file) with the Ed25519 admin key, and serves it with the files on port 47821.
- Each computer runs an **update agent**. On Windows it's a scheduled task (`WildLinkAgent`) that runs `WildLink.exe --agent` as SYSTEM, so it can replace the program in Program Files. On the Mac it runs inside the app.
- The agent is nudged when the admin publishes. It also hears the admin's announcement and checks every 20 minutes anyway. It downloads the new build, verifies the signature against the public key compiled into Wild Link, checks the SHA-256, swaps the program file and restarts. An open chat window shows "Updating…", reconnects by itself, and then shows what changed. If the window was closed, a system notification says Wild Link was updated. The note's text lives in `NEWS` at the top of the script in `ui.html`: edit it for each release.
- **Outside the office too.** The same signed manifest is put on the landing page (`https://link.wildchildstudios.com/update/manifest.json`), and every agent looks there once an hour, so a computer that never sees the admin's computer still updates itself. The page sends it to the GitHub release for the program, which it checks against the manifest like any other. A copy that can't install by itself (never installed, or a Mac app owned by another user) shows "Wild Link X.Y.Z is available" with an Update button that opens the download page.
- Nothing unsigned is ever installed, and versions never go backwards. Updates are fetched only from private LAN addresses and from that one page, and the page can't hand out anything the admin key didn't sign: signature and SHA-256 are checked the same way wherever the files come from. `.github/workflows/update-test.yml` proves both halves on a real Windows computer and a real Mac.

Ports: TCP 47821 (chat, files, updates), UDP 47822 (discovery), TCP 47823 (update agent). The Windows installer opens all three for `WildLink.exe` on every network type.

## Public download page

`site/` is a one-page download site, served by Cloudflare at https://link.wildchildstudios.com/download (settings in `wrangler.jsonc`). It always installs the newest GitHub release, so a new version needs no change there. After editing the page: `npx wrangler deploy`.

The page leads with a one-line install for each system, which is also the quickest way to put Wild Link on a computer:

```
irm https://link.wildchildstudios.com/win | iex          # Windows: Terminal or PowerShell
curl -fsSL https://link.wildchildstudios.com/mac | sh    # Mac: Terminal
```

The lines run `site/win` and `site/mac`, which download the newest release, install it and open it. The builds aren't signed by a verified publisher, so the same files downloaded in a browser stop at "Windows protected your PC" or Apple's "could not verify"; a file fetched from a terminal isn't marked as an internet download, so those screens don't come up. Windows still asks the usual "allow this app to make changes" question. `.github/workflows/install-test.yml` runs the Mac line on GitHub's Macs whenever `site/mac` changes.

## GIF search

`worker.js` runs on the landing page beside the static files. Wild Link on every computer asks it for GIFs (`/gif/trending`, `/gif/search?q=`), and it asks GIPHY with the one key, which is stored at Cloudflare as a secret and is never in this repository or in the app. A free GIPHY key allows 100 searches an hour for everybody together, so the worker remembers each answer (trending for 10 minutes, a search for an hour) and keeps handing out the last one it had if GIPHY says the hour is used up.

Setting the key, once, on a computer that is signed in to Cloudflare (`npx wrangler login`):

```
npx wrangler deploy
npx wrangler secret put GIPHY_KEY
```

The second line asks for the key and stores it. Until it is set the GIF tab says search isn't available, and offers a box for a person to paste a key of their own, which that one computer then uses directly. Versions before 4.1.4 don't know about the landing page's search and only work with a key of their own.

## Emoji

`emoji/Noto-3D-watch.ttf` is Google's Noto emoji font (3D style, SIL Open Font License, `emoji/LICENSE`). It is built into the Windows and Linux programs and the window uses it for every emoji; the Mac program leaves it out and shows Apple's. It is why the Windows program is about 35 MB larger than before 4.1.4. The picker's list is `emoji/list.json`, made by `python emoji/make_list.py path/to/emoji-test.txt` from Unicode's emoji list.

## Releasing a new version

1. Raise `appVersion` in `main.go`.
2. Commit, then `git tag vX.Y.Z && git push origin vX.Y.Z`.
3. GitHub Actions builds the Windows installer, the native Mac app (on a Mac runner) and `WildLink-X.Y.Z-update.zip`, and publishes a release.
4. On the admin computer, open *Admin → Check GitHub for updates → Publish*. The office updates within a minute.
5. Still on the admin computer, run `sh publish-web.sh`. It copies the manifest Admin just signed to the landing page, and every other computer with Wild Link 4.1.3 or later updates itself within the hour. Commit `site/update/` afterwards, so a later deploy of the page doesn't take the version off it.

## Building by hand

Requires Go 1.22+ (no other dependencies) and NSIS.

```
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-H windowsgui -s -w" -o WildLink.exe .
makensis -DVERSION=4.1.3 installer.nsi     # WildLink-Setup.exe
go test ./...
```

The Mac app is `mac/main.swift` (a WKWebView window) around the Go service; see the `mac` job in `.github/workflows/release.yml`. To change the admin key, generate a new Ed25519 key pair and replace `updatePublicKey` in `update.go`. Every computer then needs one manual reinstall.

## Where things are

- Received files: `Downloads\WildLink Files` (`~/Downloads/WildLink Files` on Mac); copies of dropped-in files you sent go in `Sent`.
- Settings, history, log: `%APPDATA%\WildLink` (`~/Library/Application Support/WildLink`).
- Update agent state and log: `C:\ProgramData\WildLink\agent.log`.

## Troubleshooting

- **Nobody shows up:** the network is probably set to *Public* in Windows. Set it to *Private*, or check that the firewall allows `WildLink.exe`.
- **Works on cable but not Wi-Fi:** turn off "AP/client isolation" on the router, or use *Settings → Add someone by IP address*.
- **SmartScreen / "Apple could not verify":** the builds aren't code-signed, so a browser download is stopped. Install with the one-line command on the download page instead. To open a file that's already downloaded: on Windows click *More info → Run anyway*; on a Mac click *Done*, then *System Settings → Privacy & Security → Open Anyway*. Updates installed by the agent don't show these prompts.
- **A computer says "update once by hand":** it runs Wild Link 2.x, which has no update agent. Open the install link on it once.

Traffic stays on the local network and isn't encrypted, so use Wild Link on a trusted office network. Updates are signed, so they can't be forged.

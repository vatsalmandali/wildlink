#!/bin/sh
# Puts the version this computer's Admin has published on the landing page, so every
# computer with Wild Link installs it, not only the ones in the office.
#
# Run it on the admin computer after Admin -> Publish. It copies the signed manifest
# (nothing secret: it is what the office computers already download) into site/update/
# and puts the page online. The programs themselves stay on the GitHub release; the
# page sends each computer there, and the computer checks them against the manifest.
set -e
cd "$(dirname "$0")"
REPO=vatsalmandali/wildlink
mkdir -p site/update
curl -fsS http://127.0.0.1:47821/update/manifest.json -o site/update/manifest.json
curl -fsS http://127.0.0.1:47821/update/manifest.sig -o site/update/manifest.sig
V=$(sed -n 's/.*"version": *"\([0-9.]*\)".*/\1/p' site/update/manifest.json | head -1)
[ -n "$V" ] || { echo "Admin on this computer has not published a version yet."; exit 1; }
# every file the manifest names must be on the release, or computers would be told
# about a version they cannot download
for name in $(sed -n 's/.*"name": *"\([^"]*\)".*/\1/p' site/update/manifest.json); do
  curl -fsIL -o /dev/null "https://github.com/$REPO/releases/download/v$V/$name" ||
    { echo "$name is not on the GitHub release v$V, so $V was not put on the page."; exit 1; }
done
echo "Putting Wild Link $V on the landing page"
npx wrangler deploy

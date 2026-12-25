//go:build !darwin

package main

import _ "embed"

// The emoji pictures for Windows and Linux. A Mac has Apple's and doesn't carry these.
//
//go:embed emoji/Noto-3D-watch.ttf
var emojiFont []byte

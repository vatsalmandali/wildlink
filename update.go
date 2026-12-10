package main

// Signed updates.
//
// The admin's copy of Wild Link signs a small manifest (version + SHA-256 of each
// installer) with the private admin key. Every computer checks that signature with
// the public key below before it downloads or installs anything, so nobody else on
// the network can push software to the office, even though updates travel over
// plain HTTP on the LAN.

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// updatePublicKey verifies update manifests. The matching private key lives only in
// the admin's WildLink-Admin.key file. It can be replaced at build time with
// -ldflags "-X main.updatePublicKey=...".
var updatePublicKey = "aETRa/1QtZcGRa61uCCAHFpvmsxiKdL89z+Aqw36JTE="

const adminKeyHeader = "WILDLINK-ADMIN-KEY-V1"

type ManifestFile struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Manifest describes one published version. Files is keyed by platform:
// "windows" (the bare WildLink.exe), "mac" (WildLink-mac.zip) and "setup"
// (WildLink-Setup.exe, used for first installs).
type Manifest struct {
	App       string                  `json:"app"`
	Version   string                  `json:"version"`
	Notes     string                  `json:"notes,omitempty"`
	Published int64                   `json:"published"`
	Files     map[string]ManifestFile `json:"files"`
}

func publicKey() ed25519.PublicKey {
	b, err := base64.StdEncoding.DecodeString(updatePublicKey)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil
	}
	return ed25519.PublicKey(b)
}

// verifyManifest checks raw (the exact manifest bytes) against a base64 signature.
func verifyManifest(raw []byte, sigB64 string) (*Manifest, error) {
	pk := publicKey()
	if pk == nil {
		return nil, errors.New("no update key built in")
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sigB64))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return nil, errors.New("bad signature encoding")
	}
	if !ed25519.Verify(pk, raw, sig) {
		return nil, errors.New("signature does not match the admin key")
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("bad manifest: %v", err)
	}
	if m.App != appName || m.Version == "" {
		return nil, errors.New("manifest is not for Wild Link")
	}
	return &m, nil
}

func signManifest(priv ed25519.PrivateKey, m Manifest) ([]byte, string) {
	raw, _ := json.MarshalIndent(m, "", "  ")
	return raw, base64.StdEncoding.EncodeToString(ed25519.Sign(priv, raw))
}

// parseAdminKey reads a WildLink-Admin.key file and checks it matches the built-in public key.
func parseAdminKey(b []byte) (ed25519.PrivateKey, error) {
	lines := strings.Fields(strings.TrimPrefix(string(b), "\ufeff"))
	if len(lines) < 2 || lines[0] != adminKeyHeader {
		return nil, errors.New("this isn't a Wild Link admin key file")
	}
	seed, err := base64.StdEncoding.DecodeString(lines[1])
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("the admin key file is damaged")
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pk := publicKey()
	if pk == nil || !pk.Equal(priv.Public()) {
		return nil, errors.New("this admin key belongs to a different Wild Link build")
	}
	return priv, nil
}

// platformKey is the manifest file this computer installs.
func platformKey() string {
	switch runtime.GOOS {
	case "windows":
		return "windows"
	case "darwin":
		return "mac"
	}
	return runtime.GOOS
}

// newerVersion reports whether dotted version a is newer than b (2.10.0 > 2.9.3).
func newerVersion(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < 4; i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(strings.TrimSpace(pa[i]))
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(strings.TrimSpace(pb[i]))
		}
		if x != y {
			return x > y
		}
	}
	return false
}

// validHost accepts "ip:port" on a private or loopback IPv4 address only, so an
// update can never be fetched from the internet or some other odd place.
func validHost(h string) bool {
	host, port, err := net.SplitHostPort(h)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.To4() == nil || !(ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()) {
		return false
	}
	p, err := strconv.Atoi(port)
	return err == nil && p > 0 && p < 65536
}

var updateHTTP = &http.Client{Timeout: 8 * time.Second}

// fetchManifest downloads and verifies the manifest an update host publishes.
func fetchManifest(host string) (*Manifest, error) {
	if !validHost(host) {
		return nil, fmt.Errorf("refusing update host %q", host)
	}
	get := func(path string) ([]byte, error) {
		resp, err := updateHTTP.Get("http://" + host + path)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, fmt.Errorf("%s: status %d", path, resp.StatusCode)
		}
		return io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	}
	raw, err := get("/update/manifest.json")
	if err != nil {
		return nil, err
	}
	sig, err := get("/update/manifest.sig")
	if err != nil {
		return nil, err
	}
	return verifyManifest(raw, string(sig))
}

// downloadVerified fetches one manifest file into dest and checks size and SHA-256.
func downloadVerified(host string, f ManifestFile, dest string) error {
	if f.Name == "" || f.Size <= 0 || len(f.SHA256) != 64 {
		return errors.New("manifest entry incomplete")
	}
	c := &http.Client{Timeout: 30 * time.Minute}
	resp, err := c.Get("http://" + host + "/update/files/" + f.Name)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("download status %d", resp.StatusCode)
	}
	out, err := os.Create(dest)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := bigCopy(io.MultiWriter(out, h), io.LimitReader(resp.Body, f.Size+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && n != f.Size {
		err = fmt.Errorf("download size %d, expected %d", n, f.Size)
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != strings.ToLower(f.SHA256) {
		err = errors.New("download checksum does not match the signed manifest")
	}
	if err != nil {
		os.Remove(dest)
	}
	return err
}

// fileSHA256 hashes a file on disk.
func fileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := bigCopy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, err
}

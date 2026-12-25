// Helper for .github/workflows/update-test.yml. It stands in for the two things a
// real update needs and a test must not touch: the admin's signing key and the
// landing page.
//
//	updtest key  <seedfile>                              make a throwaway key, print its public half
//	updtest sign <seedfile> <site> <version> <key=file>  put a signed version on the page (key: windows, mac, setup)
//	updtest flip <file>                                  change one byte of a file that was already signed
//	updtest serve <site> <addr>                          serve the page, sending each version's files on the way GitHub does
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type file struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type manifest struct {
	App       string          `json:"app"`
	Version   string          `json:"version"`
	Notes     string          `json:"notes,omitempty"`
	Published int64           `json:"published"`
	Files     map[string]file `json:"files"`
}

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func main() {
	if len(os.Args) < 3 {
		log.Fatal("usage: updtest key|sign|flip|serve ...")
	}
	switch os.Args[1] {
	case "key":
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		must(err)
		must(os.MkdirAll(filepath.Dir(os.Args[2]), 0o755))
		must(os.WriteFile(os.Args[2], []byte(base64.StdEncoding.EncodeToString(priv.Seed())), 0o600))
		fmt.Println(base64.StdEncoding.EncodeToString(pub))
	case "sign":
		b, err := os.ReadFile(os.Args[2])
		must(err)
		seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
		must(err)
		site, version := os.Args[3], os.Args[4]
		m := manifest{App: "WildLink", Version: version, Notes: "Update test", Published: time.Now().Unix(), Files: map[string]file{}}
		for _, kv := range os.Args[5:] {
			key, path, _ := strings.Cut(kv, "=")
			data, err := os.ReadFile(path)
			must(err)
			sum := sha256.Sum256(data)
			name := filepath.Base(path)
			m.Files[key] = file{Name: name, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
			dir := filepath.Join(site, "release", "v"+version)
			must(os.MkdirAll(dir, 0o755))
			must(os.WriteFile(filepath.Join(dir, name), data, 0o644))
		}
		raw, _ := json.MarshalIndent(m, "", "  ")
		sig := base64.StdEncoding.EncodeToString(ed25519.Sign(ed25519.NewKeyFromSeed(seed), raw))
		must(os.MkdirAll(filepath.Join(site, "update"), 0o755))
		must(os.WriteFile(filepath.Join(site, "update", "manifest.json"), raw, 0o644))
		must(os.WriteFile(filepath.Join(site, "update", "manifest.sig"), []byte(sig), 0o644))
		fmt.Println("signed", version)
	case "flip":
		data, err := os.ReadFile(os.Args[2])
		must(err)
		data[len(data)/2] ^= 0xff
		must(os.WriteFile(os.Args[2], data, 0o644))
	case "serve":
		site := os.Args[2]
		files := http.FileServer(http.Dir(site))
		http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			// the real page's _redirects line: /update/files/:version/:name -> the GitHub release
			if rest, ok := strings.CutPrefix(r.URL.Path, "/update/files/"); ok {
				http.Redirect(w, r, "/release/v"+rest, http.StatusFound)
				return
			}
			w.Header().Set("Cache-Control", "no-cache")
			files.ServeHTTP(w, r)
		})
		log.Fatal(http.ListenAndServe(os.Args[3], nil))
	default:
		log.Fatal("unknown command ", os.Args[1])
	}
}

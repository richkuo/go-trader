package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"trading-scheduler/internal/testinventory"
)

const schema = 1

type request struct {
	Schema int      `json:"schema"`
	Files  []string `json:"files"`
}

type fileInventory struct {
	Path         string                      `json:"path"`
	SHA256       string                      `json:"sha256"`
	Declarations []testinventory.Declaration `json:"declarations"`
}

type inventory struct {
	Schema int             `json:"schema"`
	Files  []fileInventory `json:"files"`
}

func main() {
	if err := run(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(in io.Reader, out io.Writer) error {
	dec := json.NewDecoder(in)
	dec.DisallowUnknownFields()
	var req request
	if err := dec.Decode(&req); err != nil {
		return fmt.Errorf("read request: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("read request: data after the request object")
	}
	if req.Schema != schema || req.Files == nil {
		return fmt.Errorf("read request: want schema %d and a file list", schema)
	}
	result := inventory{Schema: schema, Files: []fileInventory{}}
	var failed []error
	for _, path := range req.Files {
		file, err := read(path)
		if err != nil {
			failed = append(failed, err)
			continue
		}
		result.Files = append(result.Files, file)
	}
	if len(failed) > 0 {
		return errors.Join(failed...)
	}
	return json.NewEncoder(out).Encode(result)
}

func read(path string) (fileInventory, error) {
	local := filepath.FromSlash(path)
	if !filepath.IsLocal(local) || !strings.HasSuffix(path, "_test.go") {
		return fileInventory{}, fmt.Errorf("%q: not a local path of a Go test file", path)
	}
	src, err := os.ReadFile(local)
	if err != nil {
		return fileInventory{}, err
	}
	declarations, err := testinventory.Parse(path, src)
	if err != nil {
		return fileInventory{}, err
	}
	sum := sha256.Sum256(src)
	return fileInventory{Path: path, SHA256: hex.EncodeToString(sum[:]), Declarations: declarations}, nil
}

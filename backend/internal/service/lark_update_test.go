package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"
)

type releaseFixtures map[string][]byte

func (f releaseFixtures) RoundTrip(req *http.Request) (*http.Response, error) {
	body, ok := f[req.URL.String()]
	if !ok {
		return nil, errors.New("offline")
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}, nil
}

func releaseArchive(t *testing.T, name, body string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	w := tar.NewWriter(z)
	if err := w.WriteHeader(&tar.Header{Name: name, Size: int64(len(body)), Mode: 0700}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, body); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestCLIReleaseFallback(t *testing.T) {
	ctx := context.Background()
	name := releaseName("1.0.10")
	archive := releaseArchive(t, "lark-cli", "test")
	pkg := releaseArchive(t, "package/checksums.txt", Hash(archive)+"  "+name+"\n")
	sum := sha512.Sum512(pkg)
	f := releaseFixtures{
		npmCLI + "/latest":           JSON(Data{"name": "@larksuite/cli", "version": "1.0.10", "dist": Data{"integrity": "sha512-" + base64.StdEncoding.EncodeToString(sum[:])}}),
		npmCLI + "/-/cli-1.0.10.tgz": pkg,
		"https://registry.npmmirror.com/-/binary/lark-cli/v1.0.10/" + name: archive,
	}
	client := &http.Client{Transport: f}
	r, err := latestLarkRelease(ctx, client)
	if err != nil || r.source != "npm" || r.digest != Hash(archive) || !newerCLI("1.0.9", r.version) || newerCLI("1.1.0", r.version) {
		t.Fatal(r, err)
	}
	if _, err := r.stage(ctx, client, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	f[npmCLI+"/-/cli-1.0.10.tgz"] = []byte("changed")
	if _, err := latestLarkRelease(ctx, client); err == nil {
		t.Fatal("accepted invalid npm integrity")
	}
	for _, v := range []string{"1.1.0-rc.1", "1.1.0+build", "1.1", "v1.1.0", "../1.0.0"} {
		if stableVersion(v) {
			t.Fatal("accepted non-release", v)
		}
	}
}

func TestCLIAdminUpdate(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()
	path := s.cliPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	const old = "#!/bin/sh\necho 'lark-cli version 1.0.9'\n"
	if err := os.WriteFile(path, []byte(old), 0700); err != nil {
		t.Fatal(err)
	}
	other := Actor{Roles: []string{"oncall"}, ID: ID()}
	if _, err := s.GetLarkCLI(ctx, other); !errors.Is(err, Forbidden) {
		t.Fatal(err)
	}
	submit := func(actor Actor, action, target string) error {
		return s.transaction(ctx, func(tx pgx.Tx) error {
			_, err := s.ManageLarkCLI(ctx, tx, actor, Data{"action": action, "target_version": target})
			return err
		})
	}
	if err := submit(other, "update", "1.0.10"); !errors.Is(err, Forbidden) {
		t.Fatal(err)
	}
	if err := submit(a, "update", "1.0.10"); err == nil {
		t.Fatal("update without check")
	}
	const version = "1.0.10"
	name := releaseName(version)
	const candidate = "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'lark-cli version 1.0.10'; else echo '--no-wait --device-code --as --page-token --no-reactions'; fi\n"
	archive := releaseArchive(t, "lark-cli", candidate)
	url := "https://github.com/larksuite/cli/releases/download/v" + version + "/" + name
	f := releaseFixtures{url: archive}
	client := &http.Client{Transport: f}
	check := func(data []byte) {
		t.Helper()
		f["https://api.github.com/repos/larksuite/cli/releases/latest"] = JSON(Data{"tag_name": "v" + version, "assets": []Data{{"name": name, "digest": "sha256:" + Hash(data)}}})
		if err := s.checkCLI(ctx, client); err != nil {
			t.Fatal(err)
		}
	}
	check(archive)
	state, err := s.GetLarkCLI(ctx, a)
	if err != nil || !Bool(state, "can_update") || Str(state, "current_version") != "1.0.9" || state["digest"] != nil {
		t.Fatal(state, err)
	}
	if err := submit(a, "update", "1.0.11"); err == nil {
		t.Fatal("unverified target")
	}
	for _, bad := range [][]byte{[]byte("tampered"), releaseArchive(t, "../lark-cli", candidate), releaseArchive(t, "lark-cli", old), releaseArchive(t, "lark-cli", "#!/bin/sh\necho 'lark-cli version 1.0.10'\n")} {
		f[url] = bad
		if len(bad) > 10 {
			check(bad)
		}
		if err := s.updateCLI(ctx, client, version); err == nil {
			t.Fatal("accepted invalid update")
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != old {
			t.Fatal("old binary modified", err)
		}
	}
	f[url] = archive
	check(archive)
	s.cliUse.RLock()
	err = s.updateCLI(ctx, client, version)
	s.cliUse.RUnlock()
	if err == nil {
		t.Fatal("replaced CLI during sync")
	}
	if err = s.updateCLI(ctx, client, version); err != nil {
		t.Fatal(err)
	}
	got, err := installedCLI(ctx, path)
	if err != nil || got != version {
		t.Fatal(got, err)
	}
	if err = submit(a, "update", version); err == nil {
		t.Fatal("same version install")
	}
	if err = submit(a, "check", ""); err != nil {
		t.Fatal(err)
	}
	if err = submit(a, "check", ""); err == nil {
		t.Fatal("duplicate checks")
	}
	state, err = s.GetLarkCLI(ctx, a)
	if err != nil || Bool(state, "can_update") || Str(state, "pending") != "check" || Str(state, "current_version") != version {
		t.Fatal(state, err)
	}
	if files, err := os.ReadDir(filepath.Dir(path)); err != nil || len(files) != 1 {
		t.Fatal("staging files retained", files, err)
	}
}

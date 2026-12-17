// File selfupdate_test.go exercises SHA-256 archive verification, safe tar.gz and
// zip extraction (path traversal, symlink, and size guards), atomic binary
// replacement with permission/read-only preservation, container runtime refusal,
// and end-to-end Updater.Apply workflows against httptest release servers.
package selfupdate_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mindmain/flowsk/internal/adapter/selfupdate"
)

func boolPtr(v bool) *bool { return &v }

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type testArchiveEntry struct {
	name     string
	body     []byte
	mode     int64
	typeflag byte
	linkname string
	isDir    bool
}

func buildTarGz(t *testing.T, entries []testArchiveEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for _, e := range entries {
		tf := e.typeflag
		if tf == 0 {
			if e.isDir {
				tf = tar.TypeDir
			} else {
				tf = tar.TypeReg
			}
		}
		mode := e.mode
		if mode == 0 {
			if tf == tar.TypeDir {
				mode = 0o755
			} else {
				mode = 0o644
			}
		}
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     mode,
			Size:     int64(len(e.body)),
			Typeflag: tf,
			Linkname: e.linkname,
		}
		if tf == tar.TypeSymlink || tf == tar.TypeLink || tf == tar.TypeDir {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar WriteHeader(%q): %v", e.name, err)
		}
		if hdr.Size > 0 {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatalf("tar Write(%q): %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar Close: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("gzip Close: %v", err)
	}
	return buf.Bytes()
}

func buildRawOversizedTarGz(t *testing.T, entryName string, declaredSize int64) []byte {
	t.Helper()
	var hdr [512]byte
	copy(hdr[0:100], entryName)
	copy(hdr[100:108], "0000755\x00")
	copy(hdr[108:116], "0000000\x00")
	copy(hdr[116:124], "0000000\x00")
	copy(hdr[124:136], fmt.Sprintf("%011o\x00", declaredSize))
	copy(hdr[136:148], "00000000000\x00")
	for i := 148; i < 156; i++ {
		hdr[i] = ' '
	}
	hdr[156] = tar.TypeReg
	copy(hdr[257:263], "ustar\x00")
	copy(hdr[263:265], "00")

	var sum int
	for _, b := range hdr {
		sum += int(b)
	}
	copy(hdr[148:156], fmt.Sprintf("%06o\x00 ", sum))

	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	if _, err := gzw.Write(hdr[:]); err != nil {
		t.Fatal(err)
	}
	var eofBlocks [1024]byte
	if _, err := gzw.Write(eofBlocks[:]); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func buildZip(t *testing.T, entries []testArchiveEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{
			Name:   e.name,
			Method: zip.Deflate,
		}
		switch {
		case e.isDir:
			hdr.SetMode(os.ModeDir | 0o755)
		case e.typeflag == tar.TypeSymlink:
			hdr.SetMode(os.ModeSymlink | 0o777)
		default:
			hdr.SetMode(0o755)
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("zip CreateHeader(%q): %v", e.name, err)
		}
		if len(e.body) > 0 {
			if _, err := w.Write(e.body); err != nil {
				t.Fatalf("zip Write(%q): %v", e.name, err)
			}
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip Close: %v", err)
	}
	return buf.Bytes()
}

func TestIsRunningInContainer(t *testing.T) {
	t.Setenv("FLOWSK_DOCKER", "")
	// On non-container hosts `/.dockerenv` is absent so FLOWSK_DOCKER controls the signal cleanly.
	if _, err := os.Stat("/.dockerenv"); err != nil {
		if selfupdate.IsRunningInContainer() {
			t.Fatal("expected IsRunningInContainer() == false when /.dockerenv absent and FLOWSK_DOCKER empty")
		}
	}
	t.Setenv("FLOWSK_DOCKER", "true")
	if !selfupdate.IsRunningInContainer() {
		t.Fatal("expected IsRunningInContainer() == true when FLOWSK_DOCKER=true")
	}
	t.Setenv("FLOWSK_DOCKER", "TRUE")
	if !selfupdate.IsRunningInContainer() {
		t.Fatal("expected IsRunningInContainer() == true when FLOWSK_DOCKER=TRUE")
	}
}

func TestVerifyArchiveSHA256(t *testing.T) {
	payload := []byte("flowsk-verified-release-archive")
	goodHex := sha256Hex(payload)

	if err := selfupdate.VerifyArchiveSHA256(payload, goodHex); err != nil {
		t.Fatalf("expected valid lowercase SHA-256 to succeed: %v", err)
	}
	if err := selfupdate.VerifyArchiveSHA256(payload, strings.ToUpper(goodHex)); err != nil {
		t.Fatalf("expected valid uppercase SHA-256 to succeed: %v", err)
	}

	tampered := append([]byte(nil), payload...)
	tampered[0] ^= 0xff
	if err := selfupdate.VerifyArchiveSHA256(tampered, goodHex); err == nil {
		t.Fatal("expected tampered payload to fail SHA-256 verification")
	}

	for _, badHex := range []string{"", "deadbeef", strings.Repeat("z", 64)} {
		if err := selfupdate.VerifyArchiveSHA256(payload, badHex); err == nil {
			t.Fatalf("expected invalid hex %q to fail verification", badHex)
		}
	}
}

func TestExtractBinaryFromTarGz(t *testing.T) {
	wantBin := []byte("#!/bin/sh\necho flowsk-v1.2.0\n")

	t.Run("valid nested release layout", func(t *testing.T) {
		tgz := buildTarGz(t, []testArchiveEntry{
			{name: "flowsk_1.2.0_linux_amd64/", isDir: true},
			{name: "flowsk_1.2.0_linux_amd64/README.md", body: []byte("readme")},
			{name: "flowsk_1.2.0_linux_amd64/flowsk", body: wantBin, mode: 0o755},
		})
		got, err := selfupdate.ExtractBinaryFromTarGz(tgz, "flowsk")
		if err != nil {
			t.Fatalf("ExtractBinaryFromTarGz: %v", err)
		}
		if !bytes.Equal(got, wantBin) {
			t.Fatalf("extracted %q, want %q", got, wantBin)
		}
	})

	t.Run("rejects path traversal", func(t *testing.T) {
		for _, badName := range []string{"../flowsk", "sub/../../flowsk", "/usr/local/bin/flowsk", `dir\flowsk`} {
			tgz := buildTarGz(t, []testArchiveEntry{
				{name: badName, body: wantBin},
			})
			if _, err := selfupdate.ExtractBinaryFromTarGz(tgz, "flowsk"); err == nil {
				t.Fatalf("expected path %q to be rejected", badName)
			}
		}
	})

	t.Run("rejects symlinks and hardlinks", func(t *testing.T) {
		for _, tf := range []byte{tar.TypeSymlink, tar.TypeLink} {
			tgz := buildTarGz(t, []testArchiveEntry{
				{name: "flowsk", typeflag: tf, linkname: "/etc/passwd"},
			})
			if _, err := selfupdate.ExtractBinaryFromTarGz(tgz, "flowsk"); err == nil {
				t.Fatalf("expected link entry typeflag=%q to be rejected", tf)
			}
		}
	})

	t.Run("rejects oversized binary entry", func(t *testing.T) {
		tgz := buildRawOversizedTarGz(t, "flowsk", selfupdate.MaxBinaryExtractBytes+1)
		if _, err := selfupdate.ExtractBinaryFromTarGz(tgz, "flowsk"); err == nil {
			t.Fatal("expected oversized tar entry to be rejected")
		}
	})

	t.Run("errors when binary missing", func(t *testing.T) {
		tgz := buildTarGz(t, []testArchiveEntry{
			{name: "README.md", body: []byte("only readme")},
		})
		if _, err := selfupdate.ExtractBinaryFromTarGz(tgz, "flowsk"); err == nil {
			t.Fatal("expected missing binary error")
		}
	})
}

func TestExtractBinaryFromZip(t *testing.T) {
	wantExe := []byte("MZ-dummy-windows-binary")

	t.Run("valid windows zip layout", func(t *testing.T) {
		z := buildZip(t, []testArchiveEntry{
			{name: "flowsk_1.2.0_windows_amd64/", isDir: true},
			{name: "flowsk_1.2.0_windows_amd64/README.md", body: []byte("readme")},
			{name: "flowsk_1.2.0_windows_amd64/flowsk.exe", body: wantExe},
		})
		got, err := selfupdate.ExtractBinaryFromZip(z, "flowsk.exe")
		if err != nil {
			t.Fatalf("ExtractBinaryFromZip: %v", err)
		}
		if !bytes.Equal(got, wantExe) {
			t.Fatalf("extracted %q, want %q", got, wantExe)
		}
	})

	t.Run("rejects traversal and symlink entries", func(t *testing.T) {
		zTrav := buildZip(t, []testArchiveEntry{
			{name: "../../flowsk.exe", body: wantExe},
		})
		if _, err := selfupdate.ExtractBinaryFromZip(zTrav, "flowsk.exe"); err == nil {
			t.Fatal("expected zip traversal to be rejected")
		}

		zSym := buildZip(t, []testArchiveEntry{
			{name: "flowsk.exe", body: []byte("/etc/passwd"), typeflag: tar.TypeSymlink},
		})
		if _, err := selfupdate.ExtractBinaryFromZip(zSym, "flowsk.exe"); err == nil {
			t.Fatal("expected zip symlink to be rejected")
		}
	})

	t.Run("rejects oversized zip entry header", func(t *testing.T) {
		z := buildZip(t, []testArchiveEntry{
			{name: "flowsk.exe", body: wantExe},
		})
		// Patch uncompressed size in both local file header and central directory beyond MaxBinaryExtractBytes.
		patched := patchZipUncompressedSize(t, z, uint32(selfupdate.MaxBinaryExtractBytes+1024))
		if _, err := selfupdate.ExtractBinaryFromZip(patched, "flowsk.exe"); err == nil {
			t.Fatal("expected oversized zip entry to be rejected")
		}
	})
}

func patchZipUncompressedSize(t *testing.T, zipBytes []byte, newSize uint32) []byte {
	t.Helper()
	out := append([]byte(nil), zipBytes...)
	// Local file header signature PK\x03\x04 -> uncompressed size at offset 22.
	lfhSig := []byte{0x50, 0x4b, 0x03, 0x04}
	idx := bytes.Index(out, lfhSig)
	if idx < 0 || idx+26 > len(out) {
		t.Fatal("failed to locate zip local file header")
	}
	binary.LittleEndian.PutUint32(out[idx+22:idx+26], newSize)

	// Central directory header signature PK\x01\x02 -> uncompressed size at offset 24.
	cdhSig := []byte{0x50, 0x4b, 0x01, 0x02}
	cdIdx := bytes.Index(out, cdhSig)
	if cdIdx < 0 || cdIdx+28 > len(out) {
		t.Fatal("failed to locate zip central directory header")
	}
	binary.LittleEndian.PutUint32(out[cdIdx+24:cdIdx+28], newSize)
	return out
}

func TestReplaceExecutableAtomicAndPermissionPreservation(t *testing.T) {
	dir := t.TempDir()
	execPath := filepath.Join(dir, "flowsk")
	oldBytes := []byte("old-binary-content")
	newBytes := []byte("new-binary-content-0755")

	if err := os.WriteFile(execPath, oldBytes, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := selfupdate.ReplaceExecutableAtomic(execPath, newBytes); err != nil {
		t.Fatalf("ReplaceExecutableAtomic: %v", err)
	}

	got, err := os.ReadFile(execPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, newBytes) {
		t.Fatalf("got %q, want %q", got, newBytes)
	}
	info, err := os.Stat(execPath)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("expected executable permission bit set, got %o", info.Mode().Perm())
	}

	// Ensure no leftover staging temp files remain in parent directory.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "flowsk" {
		t.Fatalf("expected only 'flowsk' in dir after atomic swap, got %+v", entries)
	}

	// Read-only parent directory must return actionable permission guidance and preserve old/new binary untouched.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		roDir := filepath.Join(t.TempDir(), "ro-bin")
		if err := os.MkdirAll(roDir, 0o755); err != nil {
			t.Fatal(err)
		}
		roExec := filepath.Join(roDir, "flowsk")
		if err := os.WriteFile(roExec, oldBytes, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(roDir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })

		err := selfupdate.ReplaceExecutableAtomic(roExec, newBytes)
		if err == nil {
			t.Fatal("expected permission error when replacing executable inside 0555 directory")
		}
		if !strings.Contains(err.Error(), "permissions") && !strings.Contains(err.Error(), "sudo") {
			t.Fatalf("expected actionable permission/sudo guidance, got: %v", err)
		}
		preserved, readErr := os.ReadFile(roExec)
		if readErr != nil || !bytes.Equal(preserved, oldBytes) {
			t.Fatalf("expected existing binary to remain intact after permission error, got %q (err=%v)", preserved, readErr)
		}
	}
}

func TestUpdaterApplyWorkflowsAndSecurityGates(t *testing.T) {
	ctx := context.Background()

	t.Run("refuses binary self-update inside container", func(t *testing.T) {
		var hit bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hit = true
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		u := selfupdate.NewUpdater(selfupdate.Config{
			HTTPClient:    srv.Client(),
			GitHubAPIBase: srv.URL,
			InContainer:   boolPtr(true),
		})
		_, err := u.Apply(ctx, selfupdate.ApplyInput{ExecPath: filepath.Join(t.TempDir(), "flowsk")})
		if !errors.Is(err, selfupdate.ErrContainerUnsupported) {
			t.Fatalf("expected ErrContainerUnsupported, got %v", err)
		}
		if !strings.Contains(err.Error(), "flowsk update --docker") {
			t.Fatalf("expected 'flowsk update --docker' guidance, got %v", err)
		}
		if hit {
			t.Fatal("expected zero HTTP requests when container runtime guard rejects self-update")
		}
	})

	t.Run("valid tar.gz self-update with symlink resolution and SHA-256 verification", func(t *testing.T) {
		newBin := []byte("#!/bin/sh\necho v1.5.0\n")
		archiveName := "flowsk_1.5.0_linux_amd64.tar.gz"
		archiveBytes := buildTarGz(t, []testArchiveEntry{
			{name: "flowsk_1.5.0_linux_amd64/README.md", body: []byte("Flowsk")},
			{name: "flowsk_1.5.0_linux_amd64/flowsk", body: newBin, mode: 0o755},
		})
		archiveSum := sha256Hex(archiveBytes)
		checksumsTXT := fmt.Sprintf("%s  %s\n", archiveSum, archiveName)

		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/mindmain/flowsk/releases/latest":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"tag_name":     "v1.5.0",
					"html_url":     "https://github.com/mindmain/flowsk/releases/tag/v1.5.0",
					"published_at": "2026-12-17T10:00:00Z",
					"assets": []map[string]any{
						{"name": archiveName, "browser_download_url": srv.URL + "/dl/" + archiveName, "size": len(archiveBytes)},
						{"name": "checksums.txt", "browser_download_url": srv.URL + "/dl/checksums.txt", "size": len(checksumsTXT)},
					},
				})
			case "/dl/" + archiveName:
				_, _ = w.Write(archiveBytes)
			case "/dl/checksums.txt":
				_, _ = w.Write([]byte(checksumsTXT))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		binDir := t.TempDir()
		realExec := filepath.Join(binDir, "flowsk-real")
		if err := os.WriteFile(realExec, []byte("old-v1.0.0"), 0o755); err != nil {
			t.Fatal(err)
		}
		symlinkExec := filepath.Join(binDir, "flowsk")
		if err := os.Symlink(realExec, symlinkExec); err != nil {
			t.Fatal(err)
		}

		u := selfupdate.NewUpdater(selfupdate.Config{
			HTTPClient:     srv.Client(),
			GitHubAPIBase:  srv.URL,
			InContainer:    boolPtr(false),
			CurrentVersion: "v1.0.0",
			GOOS:           "linux",
			GOARCH:         "amd64",
		})
		res, err := u.Apply(ctx, selfupdate.ApplyInput{ExecPath: symlinkExec})
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if !res.Updated || res.Status != "updated" || !res.UpdateAvailable {
			t.Fatalf("unexpected ApplyResult: %+v", res)
		}
		if res.LatestVersion != "v1.5.0" || res.ArchiveName != archiveName || res.SHA256 != archiveSum {
			t.Fatalf("unexpected metadata in ApplyResult: %+v", res)
		}
		gotBin, err := os.ReadFile(realExec)
		if err != nil || !bytes.Equal(gotBin, newBin) {
			t.Fatalf("expected symlink target %q to contain %q, got %q (err=%v)", realExec, newBin, gotBin, err)
		}
	})

	t.Run("valid windows zip self-update with pinned TargetVersion and Force", func(t *testing.T) {
		newExe := []byte("MZ-windows-v1.2.0")
		archiveName := "flowsk_1.2.0_windows_amd64.zip"
		archiveBytes := buildZip(t, []testArchiveEntry{
			{name: "flowsk.exe", body: newExe},
		})
		archiveSum := sha256Hex(archiveBytes)

		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/mindmain/flowsk/releases/tags/v1.2.0":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"tag_name": "v1.2.0",
					"html_url": "https://github.com/mindmain/flowsk/releases/tag/v1.2.0",
					"assets": []map[string]any{
						{"name": archiveName, "browser_download_url": srv.URL + "/dl/" + archiveName},
						{"name": "checksums.txt", "browser_download_url": srv.URL + "/dl/checksums.txt"},
					},
				})
			case "/dl/" + archiveName:
				_, _ = w.Write(archiveBytes)
			case "/dl/checksums.txt":
				_, _ = fmt.Fprintf(w, "%s  %s\n", archiveSum, archiveName)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		execPath := filepath.Join(t.TempDir(), "flowsk.exe")
		if err := os.WriteFile(execPath, []byte("old-exe"), 0o755); err != nil {
			t.Fatal(err)
		}

		u := selfupdate.NewUpdater(selfupdate.Config{
			HTTPClient:     srv.Client(),
			GitHubAPIBase:  srv.URL,
			InContainer:    boolPtr(false),
			CurrentVersion: "v1.2.0",
			GOOS:           "windows",
			GOARCH:         "amd64",
		})
		// Without Force, v1.2.0 == v1.2.0 returns up_to_date.
		noForce, err := u.Apply(ctx, selfupdate.ApplyInput{ExecPath: execPath, TargetVersion: "1.2.0"})
		if err != nil {
			t.Fatalf("Apply without force: %v", err)
		}
		if noForce.Status != "up_to_date" || noForce.Updated {
			t.Fatalf("expected up_to_date without Force, got %+v", noForce)
		}

		// With Force, downloads and swaps zip payload cleanly.
		forced, err := u.Apply(ctx, selfupdate.ApplyInput{ExecPath: execPath, TargetVersion: "1.2.0", Force: true})
		if err != nil {
			t.Fatalf("Apply with force: %v", err)
		}
		if !forced.Updated || forced.Status != "updated" {
			t.Fatalf("expected forced update, got %+v", forced)
		}
		gotExe, err := os.ReadFile(execPath)
		if err != nil || !bytes.Equal(gotExe, newExe) {
			t.Fatalf("expected %q, got %q (err=%v)", newExe, gotExe, err)
		}
	})

	t.Run("tampered archive fails SHA-256 gate before extraction and leaves binary intact", func(t *testing.T) {
		archiveName := "flowsk_2.0.0_darwin_arm64.tar.gz"
		validArchive := buildTarGz(t, []testArchiveEntry{
			{name: "flowsk", body: []byte("real")},
		})
		// Non-tar/non-gzip garbage proves SHA-256 verification runs before gzip/tar parsing.
		tamperedPayload := []byte("NOT-GZIP-TAMPERED-BYTES")
		wrongExpectedSum := sha256Hex(validArchive)

		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/mindmain/flowsk/releases/latest":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"tag_name": "v2.0.0",
					"assets": []map[string]any{
						{"name": archiveName, "browser_download_url": srv.URL + "/dl/" + archiveName},
						{"name": "checksums.txt", "browser_download_url": srv.URL + "/dl/checksums.txt"},
					},
				})
			case "/dl/" + archiveName:
				_, _ = w.Write(tamperedPayload)
			case "/dl/checksums.txt":
				_, _ = fmt.Fprintf(w, "%s  %s\n", wrongExpectedSum, archiveName)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		execPath := filepath.Join(t.TempDir(), "flowsk")
		orig := []byte("original-safe-binary")
		if err := os.WriteFile(execPath, orig, 0o755); err != nil {
			t.Fatal(err)
		}

		u := selfupdate.NewUpdater(selfupdate.Config{
			HTTPClient:     srv.Client(),
			GitHubAPIBase:  srv.URL,
			InContainer:    boolPtr(false),
			CurrentVersion: "v1.0.0",
			GOOS:           "darwin",
			GOARCH:         "arm64",
		})
		_, err := u.Apply(ctx, selfupdate.ApplyInput{ExecPath: execPath})
		if err == nil || !strings.Contains(err.Error(), "SHA-256 verification failed") {
			t.Fatalf("expected SHA-256 verification failure prior to extraction, got %v", err)
		}
		got, readErr := os.ReadFile(execPath)
		if readErr != nil || !bytes.Equal(got, orig) {
			t.Fatalf("expected original binary untouched, got %q (err=%v)", got, readErr)
		}
	})

	t.Run("unpublished and ahead states", func(t *testing.T) {
		var mode string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if mode == "unpublished" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v1.0.0",
				"html_url": "https://github.com/mindmain/flowsk/releases/tag/v1.0.0",
			})
		}))
		defer srv.Close()

		execPath := filepath.Join(t.TempDir(), "flowsk")
		if err := os.WriteFile(execPath, []byte("local"), 0o755); err != nil {
			t.Fatal(err)
		}

		u := selfupdate.NewUpdater(selfupdate.Config{
			HTTPClient:     srv.Client(),
			GitHubAPIBase:  srv.URL,
			InContainer:    boolPtr(false),
			CurrentVersion: "v2.0.0",
		})

		mode = "unpublished"
		unpub, err := u.Apply(ctx, selfupdate.ApplyInput{ExecPath: execPath})
		if err != nil || unpub.Status != "unpublished" || unpub.Updated {
			t.Fatalf("expected unpublished result, got %+v (err=%v)", unpub, err)
		}

		mode = "ahead"
		ahead, err := u.Apply(ctx, selfupdate.ApplyInput{ExecPath: execPath})
		if err != nil || ahead.Status != "ahead" || ahead.Updated {
			t.Fatalf("expected ahead result, got %+v (err=%v)", ahead, err)
		}
	})
}

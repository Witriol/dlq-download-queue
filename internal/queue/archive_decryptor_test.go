package queue

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMaybeDecryptAttemptsWithoutPassword(t *testing.T) {
	d := &commandArchiveDecryptor{command: "false"}
	attempted, err := d.MaybeDecrypt(context.Background(), "/data/a.zip", "/data", "")
	if !attempted {
		t.Fatalf("expected attempted=true when archive extension matches")
	}
	if err == nil {
		t.Fatalf("expected command error")
	}
}

func TestMaybeDecryptRejectsRARWithoutSignature(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.rar")
	if err := os.WriteFile(path, []byte("not-a-rar"), 0o644); err != nil {
		t.Fatalf("write sample: %v", err)
	}

	d := &commandArchiveDecryptor{command: "false"}
	attempted, err := d.MaybeDecrypt(context.Background(), path, dir, "")
	if !attempted {
		t.Fatalf("expected attempted=true for invalid rar input")
	}
	if err == nil {
		t.Fatalf("expected signature validation error")
	}
	if got := err.Error(); got != "missing RAR4/RAR5 signature" {
		t.Fatalf("unexpected error %q", got)
	}
}

func TestArchiveCommandArgs7z(t *testing.T) {
	args := archiveCommandArgs("7z", "/data/a.rar", "/out dir", "pw")
	want := []string{"x", "-y", "-aoa", "-bb1", "-o/out dir", "-ppw", "/data/a.rar"}
	if len(args) != len(want) {
		t.Fatalf("args len = %d, want %d (%v)", len(args), len(want), args)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Fatalf("args[%d] = %q, want %q (all=%v)", i, args[i], want[i], args)
		}
	}
}

func TestArchiveStreamCommandArgs(t *testing.T) {
	args := archiveStreamCommandArgs("/data/a.tar.gz", "pw")
	want := []string{"x", "-so", "-ppw", "/data/a.tar.gz"}
	if len(args) != len(want) {
		t.Fatalf("args len = %d, want %d (%v)", len(args), len(want), args)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Fatalf("stream args[%d] = %q, want %q (all=%v)", i, args[i], want[i], args)
		}
	}

	tarArgs := archiveStreamTarCommandArgs("/out dir")
	tarWant := []string{"x", "-y", "-aoa", "-si", "-ttar", "-bb1", "-o/out dir"}
	if len(tarArgs) != len(tarWant) {
		t.Fatalf("tar args len = %d, want %d (%v)", len(tarArgs), len(tarWant), tarArgs)
	}
	for i := range tarWant {
		if tarArgs[i] != tarWant[i] {
			t.Fatalf("tar args[%d] = %q, want %q (all=%v)", i, tarArgs[i], tarWant[i], tarArgs)
		}
	}
}

func TestIsArchiveFile(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"/data/a.zip", true},
		{"/data/a.rar", true},
		{"/data/a.7z", true},
		{"/data/a.tar.gz", true},
		{"/data/a.bin", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := isArchiveFile(tc.in); got != tc.want {
			t.Fatalf("isArchiveFile(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestIsTarCompressedArchive(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"/data/a.tar.gz", true},
		{"/data/a.tgz", true},
		{"/data/a.tar.bz2", true},
		{"/data/a.tbz2", true},
		{"/data/a.tar.xz", true},
		{"/data/a.txz", true},
		{"/data/a.tar", false},
		{"/data/a.gz", false},
		{"/data/a.zip", false},
	}
	for _, tc := range cases {
		if got := isTarCompressedArchive(tc.in); got != tc.want {
			t.Fatalf("isTarCompressedArchive(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestMultipartArchiveFirstVolume(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"/data/a.part2.rar", "/data/a.part1.rar"},
		{"/data/a.part02.rar", "/data/a.part01.rar"},
		{"/data/a.part1.rar", "/data/a.part1.rar"},
		{"/data/a.r00", "/data/a.rar"},
		{"/data/a.r01", "/data/a.rar"},
		{"/data/a.rar", "/data/a.rar"},
	}
	for _, tc := range cases {
		if got := multipartArchiveFirstVolume(tc.in); got != tc.want {
			t.Fatalf("multipartArchiveFirstVolume(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestResolveArchiveEntryPathUsesFirstPartWhenPresent(t *testing.T) {
	dir := t.TempDir()
	part1 := filepath.Join(dir, "sample.part1.rar")
	part2 := filepath.Join(dir, "sample.part2.rar")

	if err := os.WriteFile(part1, []byte("part1"), 0o644); err != nil {
		t.Fatalf("write part1: %v", err)
	}
	if err := os.WriteFile(part2, []byte("part2"), 0o644); err != nil {
		t.Fatalf("write part2: %v", err)
	}

	got := resolveArchiveEntryPath(part2)
	if got != part1 {
		t.Fatalf("resolveArchiveEntryPath(%q) = %q, want %q", part2, got, part1)
	}
}

func TestResolveArchiveEntryPathKeepsOriginalWhenFirstPartMissing(t *testing.T) {
	dir := t.TempDir()
	part2 := filepath.Join(dir, "sample.part2.rar")
	if err := os.WriteFile(part2, []byte("part2"), 0o644); err != nil {
		t.Fatalf("write part2: %v", err)
	}

	got := resolveArchiveEntryPath(part2)
	if got != part2 {
		t.Fatalf("resolveArchiveEntryPath(%q) = %q, want %q", part2, got, part2)
	}
}

func TestMultipartArchiveGroupKey(t *testing.T) {
	cases := []struct {
		in           string
		wantKey      string
		wantExplicit bool
	}{
		{"/data/Show.part2.rar", "/data|partrar|show", true},
		{"/data/Show.part1.rar", "/data|partrar|show", true},
		{"/data/Show.rar", "/data|rstyle|show", false},
		{"/data/Show.r00", "/data|rstyle|show", true},
		{"/data/Show.bin", "", false},
	}
	for _, tc := range cases {
		gotKey, gotExplicit := multipartArchiveGroupKey(tc.in)
		if gotKey != tc.wantKey || gotExplicit != tc.wantExplicit {
			t.Fatalf("multipartArchiveGroupKey(%q) = (%q, %v), want (%q, %v)", tc.in, gotKey, gotExplicit, tc.wantKey, tc.wantExplicit)
		}
	}
}

func TestMaybeDecryptRejectsHeaderEncryptedRARWithoutPassword(t *testing.T) {
	// Construct a minimal RAR5 file with an Archive Encryption Header (type 4).
	// Layout: RAR5 signature (8) + fake CRC32 (4) + header-size vint (1) + header-type vint (4=encrypt) + padding.
	dir := t.TempDir()
	path := filepath.Join(dir, "encrypted.rar")
	data := make([]byte, 32)
	copy(data, rarV5Signature)                                    // bytes 0-7: RAR5 signature
	data[8], data[9], data[10], data[11] = 0x01, 0x02, 0x03, 0x04 // fake CRC32
	data[12] = 0x08                                               // header size vint (single byte, value=8)
	data[13] = 0x04                                               // header type vint = 4 (archive encryption header)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	d := &commandArchiveDecryptor{command: "false"}
	attempted, err := d.MaybeDecrypt(context.Background(), path, dir, "")
	if !attempted {
		t.Fatalf("expected attempted=true")
	}
	if err == nil {
		t.Fatalf("expected error for header-encrypted rar without password")
	}
	if got := err.Error(); got != "archive has header encryption, a password is required" {
		t.Fatalf("unexpected error %q", got)
	}
}

func TestMaybeDecryptAllowsHeaderEncryptedRARWithPassword(t *testing.T) {
	// Same header-encrypted RAR — but a password is provided, so validation passes
	// and the tool is attempted (it will fail since "false" is the command, but no early reject).
	dir := t.TempDir()
	path := filepath.Join(dir, "encrypted.rar")
	data := make([]byte, 32)
	copy(data, rarV5Signature)
	data[8], data[9], data[10], data[11] = 0x01, 0x02, 0x03, 0x04
	data[12] = 0x08
	data[13] = 0x04
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	d := &commandArchiveDecryptor{command: "false"}
	attempted, err := d.MaybeDecrypt(context.Background(), path, dir, "secret")
	if !attempted {
		t.Fatalf("expected attempted=true")
	}
	// Error is expected (command "false" always fails), but it must not be the early-reject message.
	if err != nil && err.Error() == "archive has header encryption, a password is required" {
		t.Fatalf("should not early-reject when password is provided")
	}
}

func TestHasRARHeaderEncryption(t *testing.T) {
	dir := t.TempDir()

	// Encrypted: RAR5 sig + CRC32 + size vint + type vint 0x04
	encPath := filepath.Join(dir, "enc.rar")
	enc := make([]byte, 32)
	copy(enc, rarV5Signature)
	enc[8], enc[9], enc[10], enc[11] = 0xAA, 0xBB, 0xCC, 0xDD
	enc[12] = 0x08 // header size vint
	enc[13] = 0x04 // type = archive encryption
	if err := os.WriteFile(encPath, enc, 0o644); err != nil {
		t.Fatalf("write enc: %v", err)
	}
	if got, err := hasRARHeaderEncryption(encPath); err != nil || !got {
		t.Fatalf("hasRARHeaderEncryption(enc) = %v, %v; want true, nil", got, err)
	}

	// Not encrypted: type vint is 0x02 (main archive header)
	plainPath := filepath.Join(dir, "plain.rar")
	plain := make([]byte, 32)
	copy(plain, rarV5Signature)
	plain[8], plain[9], plain[10], plain[11] = 0x11, 0x22, 0x33, 0x44
	plain[12] = 0x08
	plain[13] = 0x02 // type = main archive header (not encrypted)
	if err := os.WriteFile(plainPath, plain, 0o644); err != nil {
		t.Fatalf("write plain: %v", err)
	}
	if got, err := hasRARHeaderEncryption(plainPath); err != nil || got {
		t.Fatalf("hasRARHeaderEncryption(plain) = %v, %v; want false, nil", got, err)
	}
}

func TestHasRARHeaderEncryptionRAR4NotFalsePositive(t *testing.T) {
	// RAR4 files must not be falsely detected as header-encrypted.
	// Before the fix, hasRARHeaderEncryption assumed RAR5 layout and read
	// garbage bytes from a RAR4 file, which could coincidentally equal 1.
	dir := t.TempDir()
	path := filepath.Join(dir, "v4.rar")
	data := make([]byte, 32)
	copy(data, rarV4Signature)
	// Fill bytes after the 7-byte RAR4 signature with values that would trick
	// a naive parser into seeing a RAR5 encryption header (type 0x04).
	data[12] = 0x08
	data[13] = 0x04
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := hasRARHeaderEncryption(path)
	if err != nil {
		t.Fatalf("hasRARHeaderEncryption(rar4): %v", err)
	}
	if got {
		t.Fatalf("hasRARHeaderEncryption(rar4) = true; RAR4 must not be flagged as header-encrypted")
	}
}

func TestHasRARSignature(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name    string
		content []byte
		want    bool
	}{
		{name: "rar4", content: append([]byte{}, rarV4Signature...), want: true},
		{name: "rar5", content: append([]byte{}, rarV5Signature...), want: true},
		{name: "invalid", content: []byte("plain-data"), want: false},
	}
	for _, tc := range cases {
		path := filepath.Join(dir, tc.name+".rar")
		if err := os.WriteFile(path, tc.content, 0o644); err != nil {
			t.Fatalf("write %s: %v", tc.name, err)
		}
		got, err := hasRARSignature(path)
		if err != nil {
			t.Fatalf("hasRARSignature(%q): %v", path, err)
		}
		if got != tc.want {
			t.Fatalf("hasRARSignature(%q) = %v, want %v", path, got, tc.want)
		}
	}
}

func TestSplitExtractedPaths(t *testing.T) {
	// Captured from 7-Zip 25.01 `x -bb1` on a zip whose comment mimics entries.
	out := strings.Join([]string{
		"Extracting archive: c.zip",
		"--",
		"Path = c.zip",
		"Type = zip",
		"Comment = ",
		"{",
		"- victim.txt",
		"}",
		"",
		"- after blank",
		"}",
		"",
		"- Movie (2020)/",
		"- Movie (2020)/Sub dir/- dash.srt",
		"Everything is Ok",
		"",
		"Size:       1",
	}, "\n")

	paths, rest := splitExtractedPaths(out)

	got := map[string]bool{}
	for _, p := range paths {
		got[p] = true
	}
	if len(paths) != 2 || !got["Movie (2020)/"] || !got["Movie (2020)/Sub dir/- dash.srt"] {
		t.Fatalf("paths = %q", paths)
	}
	if strings.Contains(rest, "dash.srt") || !strings.Contains(rest, "Everything is Ok") {
		t.Fatalf("rest = %q", rest)
	}
}

func TestSplitExtractedPathsFailure(t *testing.T) {
	// Captured from 7-Zip 25.01 `x -bb1` with a wrong password.
	out := strings.Join([]string{
		"- s/",
		"T s/f1",
		"ERROR: Data Error in encrypted file. Wrong password? : s/f1",
		"Sub items Errors: 1",
	}, "\n")

	paths, rest := splitExtractedPaths(out)

	if len(paths) != 0 {
		t.Fatalf("paths = %q, want none without success line", paths)
	}
	want := "ERROR: Data Error in encrypted file. Wrong password? : s/f1\nSub items Errors: 1"
	if rest != want {
		t.Fatalf("rest = %q, want %q", rest, want)
	}
}

func TestAddWriteBits(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "out")
	sub := filepath.Join(dir, "d")
	file := filepath.Join(sub, "f.txt")
	unlisted := filepath.Join(dir, "other.txt")
	escape := filepath.Join(parent, "escape.txt")
	link := filepath.Join(dir, "link")

	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for _, p := range []string{file, unlisted, escape} {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	if err := os.Symlink(escape, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	// Mkdir/WriteFile modes are narrowed by the test process umask; pin them.
	start := map[string]os.FileMode{dir: 0o755, sub: 0o755, file: 0o644, unlisted: 0o644, escape: 0o644}
	for p, mode := range start {
		if err := os.Chmod(p, mode); err != nil {
			t.Fatalf("chmod %s: %v", p, err)
		}
	}

	addWriteBits(dir, []string{"d/", "d/f.txt", "link", "../escape.txt", "/abs"}, 0o020)

	want := map[string]os.FileMode{dir: 0o755, sub: 0o775, file: 0o664, unlisted: 0o644, escape: 0o644}
	for p, mode := range want {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if got := info.Mode().Perm(); got != mode {
			t.Errorf("%s: mode %o, want %o", filepath.Base(p), got, mode)
		}
	}
}

func TestAddWriteBitsNoBitsLeavesModes(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	addWriteBits(dir, []string{"f.txt"}, 0)

	info, err := os.Stat(file)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Fatalf("mode %o, want 644", got)
	}
}

func TestAddWriteBitsKeepsSetgid(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "d")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chmod(sub, 0o755|os.ModeSetgid); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	addWriteBits(dir, []string{"d/"}, 0o020)

	info, err := os.Stat(sub)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	want := 0o775 | os.ModeSetgid
	if got := info.Mode() & (os.ModePerm | os.ModeSetgid); got != want {
		t.Fatalf("mode %v, want %v", got, want)
	}
}

func TestArchiveFailureSummary(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"password prompt", errors.New("archive decrypt command failed: 7-Zip 25.01\nType = zip\n\nEnter password (will not be echoed):\n\nBreak signaled"), "wrong or missing archive password"},
		{"wrong password", errors.New("archive decrypt command failed: ERROR: Data Error in encrypted file. Wrong password? : a.mkv"), "wrong or missing archive password"},
		{"not archive", errors.New("archive decrypt command failed: Open ERROR: Cannot open the file as [zip] archive\n\nERRORS:\nIs not archive"), "not an archive"},
		{"damaged", errors.New("archive decrypt command failed: ERROR: CRC Failed : a.mkv"), "archive is damaged"},
		{"short validation error", errors.New("archive has header encryption, a password is required"), "archive has header encryption, a password is required"},
		{"unknown tool output", errors.New("archive decrypt command failed: 7-Zip 25.01\nsomething odd\nmore"), "archive extraction failed"},
	}
	for _, c := range cases {
		if got := archiveFailureSummary(c.err); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

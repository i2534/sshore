package sftp

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidatePartPathForTarget(t *testing.T) {
	longTargetLocal := filepath.Join(strings.Repeat("x", 170), strings.Repeat("y", 20)+".bin")
	longTargetRemote := "/remote/" + strings.Repeat("x", 180) + ".bin"
	// 确保两个长目标确实长到触发退化短名（否则用例测不到短名分支）。
	if got := PartName(longTargetLocal, "id1"); !strings.HasPrefix(filepath.Base(got), PartMarker) {
		t.Fatalf("fixture local target 未触发长度退化: %q", got)
	}
	if got := PartNameRemote(longTargetRemote, "id1"); !strings.HasPrefix(got[strings.LastIndex(got, "/")+1:], PartMarker) {
		t.Fatalf("fixture remote target 未触发长度退化: %q", got)
	}
	localCases := []struct {
		name    string
		part    string
		target  string
		wantErr bool
	}{
		{"local normal valid", PartName("/tmp/d/a.txt", "id1"), "/tmp/d/a.txt", false},
		{"local relative valid", "a.txt" + PartMarker + "id1-abcdef", "a.txt", false},
		{"local long degraded valid", PartName(longTargetLocal, "id1"), longTargetLocal, false},
		{"local no marker", "/tmp/d/other.part", "/tmp/d/a.txt", true},
		{"local different dir", PartName("/tmp/other/a.txt", "id1"), "/tmp/d/a.txt", true},
		{"local other target", PartName("/tmp/d/b.txt", "id1"), "/tmp/d/a.txt", true},
		{"local bak name", BakName("/tmp/d/a.txt"), "/tmp/d/a.txt", true},
		{"local short name for short target", filepath.Join("/tmp/d", ShortPartName("id1")), "/tmp/d/a.txt", true},
		{"local target itself", "/tmp/d/a.txt", "/tmp/d/a.txt", true},
		{"local empty suffix", "/tmp/d/a.txt" + PartMarker, "/tmp/d/a.txt", true},
	}
	for _, c := range localCases {
		err := validatePartPathForTarget(c.part, c.target, false)
		if (err != nil) != c.wantErr {
			t.Fatalf("%s: part=%q target=%q err=%v wantErr=%v", c.name, c.part, c.target, err, c.wantErr)
		}
	}
	remoteCases := []struct {
		name    string
		part    string
		target  string
		wantErr bool
	}{
		{"remote normal valid", PartNameRemote("/remote/d/a.txt", "id1"), "/remote/d/a.txt", false},
		{"remote long degraded valid", PartNameRemote(longTargetRemote, "id1"), longTargetRemote, false},
		{"remote no marker", "/remote/d/other.part", "/remote/d/a.txt", true},
		{"remote different dir", PartNameRemote("/remote/other/a.txt", "id1"), "/remote/d/a.txt", true},
		{"remote other target", PartNameRemote("/remote/d/b.txt", "id1"), "/remote/d/a.txt", true},
		{"remote bak name", BakNameRemote("/remote/d/a.txt"), "/remote/d/a.txt", true},
		{"remote short name for short target", "/remote/d/" + ShortPartName("id1"), "/remote/d/a.txt", true},
		{"remote target itself", "/remote/d/a.txt", "/remote/d/a.txt", true},
		{"remote empty suffix", "/remote/d/a.txt" + PartMarker, "/remote/d/a.txt", true},
	}
	for _, c := range remoteCases {
		err := validatePartPathForTarget(c.part, c.target, true)
		if (err != nil) != c.wantErr {
			t.Fatalf("%s: part=%q target=%q err=%v wantErr=%v", c.name, c.part, c.target, err, c.wantErr)
		}
	}
}

// M2：Get 的 PartPath 非本目标内部 .part 时必须拒绝（不打开、不改名、不删任意文件）。
func TestGoBackendGetRejectsInvalidPartPath(t *testing.T) {
	data := bytes.Repeat([]byte("remote-"), 50)
	cases := []struct {
		name string
		part func(localDir string) string
	}{
		{"no marker", func(d string) string { return filepath.Join(d, "victim.txt") }},
		{"other target part", func(d string) string { return PartName(filepath.Join(d, "other.txt"), "t1") }},
		{"bak name", func(d string) string { return BakName(filepath.Join(d, "target.bin")) }},
		{"other directory part", func(d string) string {
			return PartName(filepath.Join(filepath.Dir(d), "elsewhere", "target.bin"), "t1")
		}},
		{"target itself", func(d string) string { return filepath.Join(d, "target.bin") }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			remoteRoot, localDir := t.TempDir(), t.TempDir()
			writeRemote(t, remoteRoot, "src.bin", data)
			local := filepath.Join(localDir, "target.bin")
			part := c.part(localDir)
			// 预先在 part 位置放一个重要文件；拒绝时它必须原样保留（绝不能被删除/改名）。
			if err := os.MkdirAll(filepath.Dir(part), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(part, []byte("PRECIOUS"), 0o600); err != nil {
				t.Fatal(err)
			}
			g := backendForTestServer(t, remoteRoot)
			err := g.Get(TransferRequest{ID: "m2-get-" + c.name, Host: "h", Remote: "src.bin", Local: local, Atomic: true, PartPath: part}, nil)
			if err == nil {
				t.Fatal("非法 PartPath 必须被拒绝")
			}
			var te *TransferError
			if !errors.As(err, &te) {
				t.Fatalf("应为 *TransferError, got %T: %v", err, err)
			}
			if b, rerr := os.ReadFile(part); rerr != nil || string(b) != "PRECIOUS" {
				t.Fatalf("非法 PartPath 指向的文件被改动/删除: err=%v content=%q", rerr, b)
			}
			if filepath.Clean(part) == filepath.Clean(local) {
				// 「target itself」用例：目标原本就是我们预置的 PRECIOUS 文件，必须保持不动。
				if b, rerr := os.ReadFile(local); rerr != nil || string(b) != "PRECIOUS" {
					t.Fatalf("拒绝时不得覆盖目标本身: err=%v content=%q", rerr, b)
				}
			} else if _, serr := os.Stat(local); !os.IsNotExist(serr) {
				t.Fatalf("拒绝时不得产生目标文件: stat err=%v", serr)
			}
		})
	}
}

// M2：Put 的远端 PartPath 非本目标内部 .part 时必须拒绝，且不创建目标/不删任意远端文件。
func TestGoBackendPutRejectsInvalidPartPath(t *testing.T) {
	localData := bytes.Repeat([]byte("local-"), 50)
	cases := []struct {
		name string
		part func(remoteRoot string) string
	}{
		{"no marker", func(root string) string { return "victim.bin" }},
		{"other target part", func(root string) string { return PartNameRemote("other.bin", "t1") }},
		{"bak name", func(root string) string { return BakNameRemote("target.bin") }},
		{"other directory part", func(root string) string { return PartNameRemote("sub/target.bin", "t1") }},
		{"target itself", func(root string) string { return "target.bin" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			remoteRoot, localDir := t.TempDir(), t.TempDir()
			local := filepath.Join(localDir, "src.bin")
			if err := os.WriteFile(local, localData, 0o600); err != nil {
				t.Fatal(err)
			}
			part := c.part(remoteRoot)
			if err := os.MkdirAll(filepath.Dir(filepath.Join(remoteRoot, part)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(remoteRoot, part), []byte("PRECIOUS"), 0o600); err != nil {
				t.Fatal(err)
			}
			g := backendForTestServer(t, remoteRoot)
			err := g.Put(TransferRequest{ID: "m2-put-" + c.name, Host: "h", Remote: "target.bin", Local: local, Atomic: true, PartPath: part}, nil)
			if err == nil {
				t.Fatal("非法远端 PartPath 必须被拒绝")
			}
			var te *TransferError
			if !errors.As(err, &te) {
				t.Fatalf("应为 *TransferError, got %T: %v", err, err)
			}
			if b, rerr := os.ReadFile(filepath.Join(remoteRoot, part)); rerr != nil || string(b) != "PRECIOUS" {
				t.Fatalf("非法 PartPath 指向的远端文件被改动/删除: err=%v content=%q", rerr, b)
			}
			if part == "target.bin" {
				if b, rerr := os.ReadFile(filepath.Join(remoteRoot, "target.bin")); rerr != nil || string(b) != "PRECIOUS" {
					t.Fatalf("拒绝时不得覆盖目标本身: err=%v content=%q", rerr, b)
				}
			} else if _, serr := os.Stat(filepath.Join(remoteRoot, "target.bin")); !os.IsNotExist(serr) {
				t.Fatalf("拒绝时不得创建/覆盖目标: stat err=%v", serr)
			}
		})
	}
}

// M2：Put Resume=true 且 PartPath==""（无锚点）时不得以无 O_CREATE 打开必报 ENOENT，
// 必须按全新上传成功（O_CREATE|O_TRUNC），不信任残留 ResumeOffset。
func TestGoBackendPutResumeWithoutAnchorStartsFresh(t *testing.T) {
	remoteRoot, localDir := t.TempDir(), t.TempDir()
	data := bytes.Repeat([]byte("fresh-"), 100)
	local := filepath.Join(localDir, "src.bin")
	if err := os.WriteFile(local, data, 0o600); err != nil {
		t.Fatal(err)
	}
	g := backendForTestServer(t, remoteRoot)
	if err := g.Put(TransferRequest{ID: "m2-put-fresh", Host: "h", Remote: "dst.bin", Local: local, Atomic: true, Resume: true, ResumeOffset: 7, PartPath: ""}, nil); err != nil {
		t.Fatalf("无锚点 Resume 应按全新上传成功: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(remoteRoot, "dst.bin"))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("内容不完整/被偏移破坏: err=%v len=%d want=%d", err, len(got), len(data))
	}
	if parts := treeParts(t, remoteRoot); len(parts) != 0 {
		t.Fatalf("成功后不得残留 .part: %v", parts)
	}
}

// M2：Get Resume=true 且 PartPath=="" 时同样按全新下载处理，不信任残留 ResumeOffset。
func TestGoBackendGetResumeWithoutAnchorStartsFresh(t *testing.T) {
	remoteRoot, localDir := t.TempDir(), t.TempDir()
	data := bytes.Repeat([]byte("fresh-get-"), 80)
	writeRemote(t, remoteRoot, "src.bin", data)
	local := filepath.Join(localDir, "dst.bin")
	g := backendForTestServer(t, remoteRoot)
	if err := g.Get(TransferRequest{ID: "m2-get-fresh", Host: "h", Remote: "src.bin", Local: local, Atomic: true, Resume: true, ResumeOffset: 9, PartPath: ""}, nil); err != nil {
		t.Fatalf("无锚点 Resume 应按全新下载成功: %v", err)
	}
	got, err := os.ReadFile(local)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("内容不完整/被偏移破坏: err=%v len=%d want=%d", err, len(got), len(data))
	}
	if parts := treeParts(t, localDir); len(parts) != 0 {
		t.Fatalf("成功后不得残留 .part: %v", parts)
	}
}

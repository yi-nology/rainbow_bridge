package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yi-nology/rainbow_bridge/biz/dal/model"
)

// TestNormalizeAssetFileName 表驱动:上传文件名的归一化边界(#73)。
//
// 归一化口径:剥离目录信息(反斜杠按分隔符处理),只保留最后一段;
// 归一化后仍不安全(空/"."/".."/含 NUL/超长)⇒ 拒绝。
func TestNormalizeAssetFileName(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "普通文件名", input: "qa.png", want: "qa.png"},
		{name: "unix 路径穿越", input: "../../evil.txt", want: "evil.txt"},
		{name: "unix 单层上跳", input: "../evil.txt", want: "evil.txt"},
		{name: "windows 路径穿越", input: `..\..\evil.txt`, want: "evil.txt"},
		{name: "windows 全路径", input: `C:\Users\qa\evil.txt`, want: "evil.txt"},
		{name: "unix 全路径", input: "/etc/passwd", want: "passwd"},
		{name: "子目录路径", input: "sub/dir/qa.png", want: "qa.png"},
		{name: "尾部分隔符", input: "sub/qa.png/", want: "qa.png"},
		{name: "当前目录", input: ".", wantErr: true},
		{name: "上跳目录", input: "..", wantErr: true},
		{name: "仅分隔符", input: "/", wantErr: true},
		{name: "空名", input: "", wantErr: true},
		{name: "空白名", input: "   ", wantErr: true},
		{name: "含 NUL", input: "qa\x00.png", wantErr: true},
		{name: "超长名", input: strings.Repeat("a", maxAssetFileNameLength+1), wantErr: true},
		{name: "边界长度", input: strings.Repeat("a", maxAssetFileNameLength), want: strings.Repeat("a", maxAssetFileNameLength)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeAssetFileName(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected rejection, got %q", got)
				}
				if !errors.Is(err, ErrAssetFileNameInvalid) {
					t.Fatalf("error must wrap ErrAssetFileNameInvalid, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("normalized name = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestAssetDiskPath 表驱动:落盘路径的根目录包含校验(#73)。
func TestAssetDiskPath(t *testing.T) {
	cases := []struct {
		name     string
		relative string
		wantErr  bool
	}{
		{name: "正常相对路径", relative: "uploads/abc/qa.png"},
		{name: "上跳越界", relative: "uploads/../../evil.txt", wantErr: true},
		{name: "纯上跳", relative: "../evil.txt", wantErr: true},
		{name: "绝对路径", relative: "/etc/passwd", wantErr: true},
		{name: "空路径", relative: "", wantErr: true},
		{name: "当前目录", relative: ".", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := assetDiskPath(tc.relative)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected rejection, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != filepath.Join(dataDirectory, tc.relative) {
				t.Fatalf("path = %q, want %q", got, filepath.Join(dataDirectory, tc.relative))
			}
		})
	}
}

// TestUploadAssetNeutralizesTraversalFileName 端到端:带路径穿越意图的文件名
// 必须落在 uploads/<fileID>/ 之内,且工作目录里不得出现 data 之外的文件。
func TestUploadAssetNeutralizesTraversalFileName(t *testing.T) {
	s := newFreezeService(t)
	seedFreezeScope(t, s, "asset_qa", "default")
	ctx := adminTestContext()

	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "unix 穿越", input: "../../evil.txt", want: "evil.txt"},
		{name: "windows 穿越", input: `..\..\evil.txt`, want: "evil.txt"},
		{name: "深穿越", input: "../../../../evil.txt", want: "evil.txt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			asset, _, err := s.UploadAsset(ctx, &FileUploadInput{
				EnvironmentKey: "asset_qa",
				PipelineKey:    "default",
				FileName:       tc.input,
				ContentType:    "text/plain",
				Data:           []byte("payload"),
			})
			if err != nil {
				t.Fatalf("upload: %v", err)
			}
			if asset.FileName != tc.want {
				// 用 Errorf 而非 Fatalf:名字不对也要继续走落盘断言,
				// 否则「逃出 data 目录」这一条会被前面的断言挡住而永远不执行。
				t.Errorf("stored file name = %q, want %q", asset.FileName, tc.want)
			}
			wantPath := filepath.Join(dataDirectory, uploadDirectory, asset.FileId, tc.want)
			if _, err := os.Stat(wantPath); err != nil {
				t.Errorf("payload must land at %s: %v", wantPath, err)
			}
			// 逃逸落点:修复前 filepath.Join 会把 .. 折叠到这里 ⇒ 该文件必须不存在。
			// 直接断言这个具体路径,才能覆盖「逃到工作目录之外」的情形
			// (目录遍历断言只能看见工作目录以内)。
			escaped := filepath.Join(dataDirectory, uploadDirectory, asset.FileId, tc.input)
			if _, err := os.Stat(escaped); err == nil {
				t.Errorf("payload escaped to %s", escaped)
			}
			assertNoFileOutsideDataDir(t)
		})
	}
}

// TestGetAssetFileRejectsEscapingPath 读侧第二道防线:库里的 Path 越界时必须拒绝读取。
func TestGetAssetFileRejectsEscapingPath(t *testing.T) {
	s := newFreezeService(t)
	seedFreezeScope(t, s, "asset_qa", "default")
	ctx := adminTestContext()

	asset, _, err := s.UploadAsset(ctx, &FileUploadInput{
		EnvironmentKey: "asset_qa",
		PipelineKey:    "default",
		FileName:       "qa.png",
		ContentType:    "image/png",
		Data:           []byte("qa-image-bytes"),
	})
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	// 模拟旧数据/导入数据里的越界路径。
	// 越界后的落点是 data 之外的工作目录根 ⇒ 先在那里放一个诱饵文件:
	// 没有根目录包含校验时读取会「成功」(读到 data 之外的文件),
	// 本用例因此能证明自己判的是「越界被拒」,而不是「碰巧读不到文件」。
	decoy := "evil.txt"
	if err := os.WriteFile(decoy, []byte("decoy"), 0o644); err != nil {
		t.Fatalf("write decoy: %v", err)
	}
	if err := s.logic.db.WithContext(ctx).
		Model(&model.Asset{}).
		Where("file_id = ?", asset.FileId).
		Update("path", "uploads/../../"+decoy).Error; err != nil {
		t.Fatalf("tamper asset path: %v", err)
	}
	_, _, err = s.GetAssetFile(ctx, asset.FileId)
	if err == nil {
		t.Fatal("escaping asset path must be rejected on read")
	}
	if !strings.Contains(err.Error(), "escapes the data directory") {
		t.Fatalf("rejection must name the escape, got %v", err)
	}
}

// assertNoFileOutsideDataDir 断言工作目录里除 data 目录外没有任何文件。
func assertNoFileOutsideDataDir(t *testing.T) {
	t.Helper()
	root, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	dataRoot := filepath.Join(root, dataDirectory)
	err = filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(dataRoot, path)
		if relErr != nil {
			return relErr
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			t.Errorf("file escaped the data directory: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
}

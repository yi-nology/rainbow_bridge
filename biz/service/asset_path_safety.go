package service

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

// 资源文件名的落盘约束。
//
// multipart 的 filename 完全由调用方控制,而 filepath.Join 会把 ".." 折叠掉
// ⇒ 不做归一化时,落盘路径可以越出 uploads/<fileID>/(CWE-22 路径穿越)。
// 本文件提供两道防线:
//  1. normalizeAssetFileName:写入前把文件名归一化成「单个安全片段」;
//  2. assetDiskPath:落盘前把相对路径解析成 data 目录内的绝对路径,越界即拒绝。
//
// 归档侧另有同款思路的实现(biz/service/archive_entries.go 的 archiveEntryName /
// resourceDiskPath),资产上传侧此前没有 ⇒ 见 issue #73。

const (
	// maxAssetFileNameLength 单个文件名片段的字节上限(与常见文件系统的 NAME_MAX 对齐)。
	// 超限直接拒绝,不做静默截断:截断会让落库名与磁盘名不一致,反而更难审计。
	maxAssetFileNameLength = 255
)

// ErrAssetFileNameInvalid 表示上传文件名不满足落盘约束。
var ErrAssetFileNameInvalid = errors.New("asset file name is not a safe file name")

// normalizeAssetFileName 把调用方给的文件名归一化为单个落盘片段。
//
// 取名规则:
//   - 反斜杠按分隔符处理(Windows 客户端会带全路径),统一按 "/" 切分后只取最后一段;
//   - 归一化后为空、"."、".."、仍含分隔符或含 NUL ⇒ 拒绝;
//   - 超过 maxAssetFileNameLength 字节 ⇒ 拒绝。
//
// 只取最后一段意味着 "../../evil.txt" 落成 "evil.txt"(路径信息被剥离),
// 这与归档侧 archiveEntryName 的取向一致,也正是 OWASP 对文件上传的建议做法。
func normalizeAssetFileName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("%w: file name is empty", ErrAssetFileNameInvalid)
	}
	if strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("%w: file name contains NUL", ErrAssetFileNameInvalid)
	}
	name = path.Base(strings.ReplaceAll(name, "\\", "/"))
	if name == "." || name == ".." || name == "/" {
		return "", fmt.Errorf("%w: %q", ErrAssetFileNameInvalid, raw)
	}
	if strings.ContainsAny(name, "/\\") {
		return "", fmt.Errorf("%w: %q", ErrAssetFileNameInvalid, raw)
	}
	if len(name) > maxAssetFileNameLength {
		return "", fmt.Errorf("%w: file name is longer than %d bytes", ErrAssetFileNameInvalid, maxAssetFileNameLength)
	}
	return name, nil
}

// assetDiskPath 把库里的相对路径解析为 data 目录内的落盘路径,并确认它没有越界。
//
// 读侧的第二道防线:asset.Path 来自数据库,可能是旧数据或导入数据,
// 不假设它一定安全 ⇒ 越界即拒绝,不做任何读写。
func assetDiskPath(relative string) (string, error) {
	trimmed := strings.TrimSpace(relative)
	if trimmed == "" {
		return "", errors.New("asset path is empty")
	}
	if filepath.IsAbs(trimmed) || filepath.VolumeName(trimmed) != "" {
		return "", fmt.Errorf("asset path %q is not relative", relative)
	}
	root, err := filepath.Abs(dataDirectory)
	if err != nil {
		return "", err
	}
	full, err := filepath.Abs(filepath.Join(root, trimmed))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, full)
	if err != nil {
		return "", err
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("asset path %q escapes the data directory", relative)
	}
	return filepath.Join(dataDirectory, trimmed), nil
}

package sourcearchive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"path"
	"sort"
	"time"
)

// MemoryFile 表示由远端接口直接提交的单个源码文件。
type MemoryFile struct {
	Path       string
	Content    []byte
	Executable bool
}

// ArchiveMemory 将内存中的文件集合校验并打包为与本地 Archive 同格式的单段 .tar.gz。
// 全程不触碰本地磁盘，复用 cleanPath、敏感路径、私钥扫描与容量限制规则。
func ArchiveMemory(ctx context.Context, writer io.Writer, files []MemoryFile, dockerfile string, limits Limits) (result Result, err error) {
	if writer == nil || len(files) == 0 {
		return result, ErrInvalidArchive
	}
	limits, err = limits.normalized()
	if err != nil {
		return result, err
	}
	explicit := dockerfile != ""
	if explicit {
		dockerfile, err = cleanPath(dockerfile, false)
		if err != nil {
			return result, ErrDockerfile
		}
		if platformReason(dockerfile, false) != "" {
			return result, &PathError{dockerfile, ErrSensitive}
		}
	}
	if int64(len(files)) > limits.MaxEntries {
		return result, ErrLimit
	}

	type prepared struct {
		path       string
		content    []byte
		executable bool
	}
	items := make([]prepared, 0, len(files))
	seen := make(map[string]bool, len(files))
	nodeDirectories := make(map[string]bool, len(files))
	var totalFileBytes int64
	hasRootDockerfile := false
	hasExplicitDockerfile := false

	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		clean, err := cleanPath(file.Path, false)
		if err != nil {
			return result, err
		}
		if seen[clean] {
			return result, &PathError{clean, ErrDuplicate}
		}
		if platformReason(clean, false) != "" {
			return result, &PathError{clean, ErrSensitive}
		}
		if prevDir, exists := nodeDirectories[clean]; exists && prevDir {
			return result, &PathError{clean, ErrInvalidArchive}
		}
		for parent := path.Dir(clean); parent != "."; parent = path.Dir(parent) {
			if parentDir, exists := nodeDirectories[parent]; exists && !parentDir {
				return result, &PathError{parent, ErrInvalidArchive}
			}
			nodeDirectories[parent] = true
		}
		seen[clean] = true
		nodeDirectories[clean] = false
		if int64(len(nodeDirectories)) > limits.MaxEntries {
			return result, ErrLimit
		}
		size := int64(len(file.Content))
		if size > limits.MaxExpandedBytes-totalFileBytes {
			return result, ErrLimit
		}
		var scanner privateScanner
		_, _ = scanner.Write(file.Content)
		if scanner.found {
			return result, &PathError{clean, ErrSensitive}
		}
		totalFileBytes += size
		if clean == "Dockerfile" {
			hasRootDockerfile = true
		}
		if explicit && clean == dockerfile {
			hasExplicitDockerfile = true
		}
		items = append(items, prepared{path: clean, content: file.Content, executable: file.Executable})
	}

	if explicit {
		if !hasExplicitDockerfile {
			return result, ErrDockerfile
		}
		result.Dockerfile = dockerfile
	} else if hasRootDockerfile {
		result.Dockerfile = "Dockerfile"
	}

	sort.Slice(items, func(i, j int) bool { return items[i].path < items[j].path })

	digest := sha256.New()
	compressed := &budgetWriter{w: io.MultiWriter(writer, digest), limit: limits.MaxCompressedBytes}
	gzipWriter := gzip.NewWriter(compressed)
	expanded := &budgetWriter{w: gzipWriter, limit: limits.MaxExpandedBytes}
	tarWriter := tar.NewWriter(expanded)

	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		mode := int64(0644)
		if item.executable {
			mode = 0755
		}
		header := &tar.Header{
			Name:     item.path,
			Mode:     mode,
			Size:     int64(len(item.content)),
			ModTime:  time.Unix(0, 0),
			Format:   tar.FormatPAX,
			Typeflag: tar.TypeReg,
		}
		if err := tarWriter.WriteHeader(header); err != nil {
			return result, err
		}
		if len(item.content) > 0 {
			if _, err := io.Copy(tarWriter, bytes.NewReader(item.content)); err != nil {
				return result, err
			}
		}
		result.Entries = append(result.Entries, Entry{
			Path: item.path,
			Size: int64(len(item.content)),
			Mode: normalizedMode(0644, item.executable),
		})
		result.FileBytes += int64(len(item.content))
	}

	if err := tarWriter.Close(); err != nil {
		return result, err
	}
	if err := gzipWriter.Close(); err != nil {
		return result, err
	}
	result.CompressedBytes = compressed.n
	result.ExpandedBytes = expanded.n
	result.SHA256 = hex.EncodeToString(digest.Sum(nil))
	return result, nil
}

package sourcearchive

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestArchiveMemoryRoundTripAndInspect(t *testing.T) {
	ctx := context.Background()
	var buf bytes.Buffer
	files := []MemoryFile{
		{Path: "src/main.go", Content: []byte("package main\nfunc main() {}\n")},
		{Path: "Dockerfile", Content: []byte("FROM scratch\n")},
		{Path: "scripts/run.sh", Content: []byte("#!/bin/sh\necho ok\n"), Executable: true},
	}
	archived, err := ArchiveMemory(ctx, &buf, files, "", Limits{})
	if err != nil {
		t.Fatalf("ArchiveMemory: %v", err)
	}
	if archived.Dockerfile != "Dockerfile" || len(archived.Entries) != 3 || archived.CompressedBytes != int64(buf.Len()) || archived.SHA256 == "" {
		t.Fatalf("打包摘要异常: %+v", archived)
	}
	inspected, err := Inspect(ctx, bytes.NewReader(buf.Bytes()), ArchiveOptions{Dockerfile: archived.Dockerfile, ExpectedSHA256: archived.SHA256})
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if inspected.SHA256 != archived.SHA256 || len(inspected.Entries) != 3 || inspected.Dockerfile != "Dockerfile" {
		t.Fatalf("Inspect 摘要不一致: got=%+v want=%+v", inspected, archived)
	}
}

func TestArchiveMemoryRejectsUnsafeOrInvalidInputs(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name       string
		files      []MemoryFile
		dockerfile string
		limits     Limits
		want       error
	}{
		{"空文件列表", nil, "", Limits{}, ErrInvalidArchive},
		{"上级越界路径", []MemoryFile{{Path: "../etc/passwd", Content: []byte("x")}}, "", Limits{}, ErrInvalidPath},
		{"绝对路径", []MemoryFile{{Path: "/app/main.go", Content: []byte("x")}}, "", Limits{}, ErrInvalidPath},
		{"重复路径", []MemoryFile{{Path: "a.txt", Content: []byte("1")}, {Path: "./a.txt", Content: []byte("2")}}, "", Limits{}, ErrDuplicate},
		{"文件与目录冲突", []MemoryFile{{Path: "app", Content: []byte("1")}, {Path: "app/main.go", Content: []byte("2")}}, "", Limits{}, ErrInvalidArchive},
		{"敏感路径 .env", []MemoryFile{{Path: ".env", Content: []byte("SECRET=1")}}, "", Limits{}, ErrSensitive},
		{"私钥正文", []MemoryFile{{Path: "cert.txt", Content: []byte("-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSj\n")}}, "", Limits{}, ErrSensitive},
		{"显式 Dockerfile 缺失", []MemoryFile{{Path: "main.go", Content: []byte("package main")}}, "docker/Dockerfile", Limits{}, ErrDockerfile},
		{"超出文件总大小上限", []MemoryFile{{Path: "big.txt", Content: bytes.Repeat([]byte("a"), 2048)}}, "", Limits{MaxCompressedBytes: 1 << 20, MaxExpandedBytes: 1024, MaxEntries: 10}, ErrLimit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			if _, err := ArchiveMemory(ctx, &buf, tc.files, tc.dockerfile, tc.limits); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

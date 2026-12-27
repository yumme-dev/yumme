package sourcearchive

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// cleanPath 接受常见 tar 的 ./ 前缀，但拒绝任何上级、绝对、跨平台盘符和模糊路径。
func cleanPath(name string, directory bool) (string, error) {
	original := name
	if len(name) > 4096 || !utf8.ValidString(name) || strings.ContainsAny(name, "\\:\x00") || strings.HasPrefix(name, "/") {
		return "", &PathError{original, ErrInvalidPath}
	}
	for strings.HasPrefix(name, "./") {
		name = strings.TrimPrefix(name, "./")
	}
	if directory {
		name = strings.TrimSuffix(name, "/")
	}
	if name == "" || name == "." {
		if directory {
			return ".", nil
		}
		return "", &PathError{original, ErrInvalidPath}
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." {
			return "", &PathError{original, ErrInvalidPath}
		}
	}
	if !fs.ValidPath(name) {
		return "", &PathError{original, ErrInvalidPath}
	}
	return name, nil
}

// platformReason returns the non-empty platform exclusion reason when a path
// matches a forbidden VCS/SSH directory or secret/private-key file name.
// Directory components are checked only for directory-level exclusions (.git,
// .ssh); secret file name patterns apply only to leaf file entries so ordinary
// source packages like "internal/domains/identity/" are never dropped. Actual
// private key contents in any file are still rejected by privateScanner.
func platformReason(name string, isDir bool) string {
	parts := strings.Split(strings.ToLower(name), "/")
	for _, part := range parts {
		if part == ".git" || part == ".ssh" {
			return "平台排除版本库或 SSH 目录"
		}
	}
	if isDir {
		return ""
	}
	base := parts[len(parts)-1]
	if base == ".env" || (strings.HasPrefix(base, ".env.") && base != ".env.example") {
		return "平台排除环境秘密文件"
	}
	switch base {
	case "id_rsa", "id_dsa", "id_ecdsa", "id_ed25519", "private.pem", "key.pem", "private_key":
		return "平台排除常见私钥文件"
	}
	if strings.HasSuffix(base, ".key") || strings.HasSuffix(base, ".p12") || strings.HasSuffix(base, ".pfx") ||
		(strings.HasSuffix(base, ".pem") && strings.Contains(base, "private")) {
		return "平台排除常见私钥文件"
	}
	return ""
}

var privateMarkers = [][]byte{
	[]byte("-----BEGIN PRIVATE KEY-----"), []byte("-----BEGIN ENCRYPTED PRIVATE KEY-----"),
	[]byte("-----BEGIN RSA PRIVATE KEY-----"), []byte("-----BEGIN DSA PRIVATE KEY-----"),
	[]byte("-----BEGIN EC PRIVATE KEY-----"), []byte("-----BEGIN OPENSSH PRIVATE KEY-----"),
	[]byte("-----BEGIN PGP PRIVATE KEY BLOCK-----"),
}

// Keep only a split marker between writes. A literal header in documentation or
// source code is harmless on its own; reject when followed by a PEM/PGP
// payload, an encrypted armor header, or a closing footer after body content.
type privateScanner struct {
	tail                                        []byte
	pending, newline, escaped, sawBody, found   bool
	run, scanned                                int
	header                                      []byte
}

func (s *privateScanner) resetPending() {
	s.pending, s.newline, s.escaped, s.sawBody = false, false, false, false
	s.run, s.scanned = 0, 0
	s.header = s.header[:0]
}

func isPEMArmorHeader(line []byte) bool {
	return bytes.HasPrefix(line, []byte("Proc-Type:")) ||
		bytes.HasPrefix(line, []byte("DEK-Info:")) ||
		bytes.HasPrefix(line, []byte("Version:"))
}

func (s *privateScanner) Write(p []byte) (int, error) {
	const prefix = "-----BEGIN "
	const maxInspect = 512
	n := len(p)
	if s.found {
		return n, nil
	}
	if len(s.tail) > 0 {
		p = append(s.tail, p...)
		s.tail = s.tail[:0]
	}
	for len(p) > 0 && !s.found {
		if s.pending {
			c := p[0]
			p = p[1:]
			s.scanned++
			if s.scanned > maxInspect {
				s.resetPending()
				continue
			}
			if s.escaped {
				s.escaped = false
				if c == 'r' || c == 'n' {
					if s.run > 0 {
						s.sawBody = true
					}
					s.newline = true
					s.run = 0
					s.header = s.header[:0]
					continue
				}
				s.resetPending()
				continue
			}
			if c == '\\' {
				s.escaped = true
				continue
			}
			if c == '\n' || c == '\r' {
				if s.run > 0 {
					s.sawBody = true
				}
				s.newline = true
				s.run = 0
				s.header = s.header[:0]
				continue
			}
			if c == ' ' || c == '\t' {
				if s.run > 0 {
					s.sawBody = true
				}
				s.run = 0
				if len(s.header) > 0 {
					s.header = append(s.header, c)
				}
				continue
			}
			if s.newline && len(s.header) < 16 {
				s.header = append(s.header, c)
				if isPEMArmorHeader(s.header) {
					s.found = true
					break
				}
				if s.sawBody && bytes.HasPrefix(s.header, []byte("-----END ")) {
					s.found = true
					break
				}
			}
			if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' {
				s.run++
				if s.run >= 24 {
					s.found = true
				}
				continue
			}
			if c == '=' || c == '-' || c == ':' || c == ',' || c == '.' {
				if c == '=' && s.run > 0 {
					s.sawBody = true
				}
				s.run = 0
				continue
			}
			s.resetPending()
			continue
		}
		i := bytes.Index(p, []byte(prefix))
		if i < 0 {
			s.tail = append(s.tail, p[max(0, len(p)-len(prefix)+1):]...)
			break
		}
		p = p[i:]
		for _, marker := range privateMarkers {
			if bytes.HasPrefix(p, marker) {
				p = p[len(marker):]
				s.resetPending()
				s.pending = true
				break
			}
			if bytes.HasPrefix(marker, p) {
				s.tail = append(s.tail, p...)
				return n, nil
			}
		}
		if !s.pending {
			p = p[1:]
		}
	}
	return n, nil
}

func normalizedMode(mode fs.FileMode, directory bool) fs.FileMode {
	if directory || mode.Perm()&0111 != 0 {
		return 0755
	}
	return 0644
}

func within(root, child string) bool {
	rel, err := filepath.Rel(root, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func openAuthorizedRoot(root string, allowed []string) (*os.Root, string, error) {
	if root == "" || len(allowed) == 0 {
		return nil, "", ErrOutsideRoot
	}
	absolute, err := filepath.Abs(root)
	if err != nil {
		return nil, "", err
	}
	real, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return nil, "", err
	}
	for _, candidate := range allowed {
		if candidate == "" {
			continue
		}
		abs, err := filepath.Abs(candidate)
		if err != nil {
			continue
		}
		authorized, err := filepath.EvalSymlinks(abs)
		if err != nil || !within(authorized, real) {
			continue
		}
		// 从可信授权根的句柄打开子目录，避免先校验字符串再打开源码路径的逃逸竞态。
		base, err := os.OpenRoot(authorized)
		if err != nil {
			return nil, "", err
		}
		relative, err := filepath.Rel(authorized, real)
		if err != nil {
			base.Close()
			return nil, "", err
		}
		opened, err := base.OpenRoot(relative)
		base.Close()
		if err != nil {
			return nil, "", err
		}
		return opened, real, nil
	}
	return nil, "", ErrOutsideRoot
}

// checkComponents 不允许用户配置通过目录链接改变 context/Dockerfile 的身份。
func checkComponents(root *os.Root, name string) error {
	if name == "." {
		return nil
	}
	parts := strings.Split(name, "/")
	for i := range parts {
		p := path.Join(parts[:i+1]...)
		info, err := root.Lstat(p)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return &PathError{p, ErrUnsupported}
		}
	}
	return nil
}

// contextReader 只在读取之间检查取消；不会另开 goroutine 或接管调用者的 reader 生命周期。
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// budgetReader 多读取至多一个字节来区分“恰好达到限制”和“超过限制”。
type budgetReader struct {
	r        io.Reader
	limit, n int64
}

func (r *budgetReader) Read(p []byte) (int, error) {
	if int64(len(p)) > r.limit-r.n+1 {
		p = p[:max(0, r.limit-r.n+1)]
	}
	if len(p) == 0 {
		return 0, ErrLimit
	}
	n, err := r.r.Read(p)
	r.n += int64(n)
	if r.n > r.limit {
		return n, ErrLimit
	}
	return n, err
}

type budgetWriter struct {
	w        io.Writer
	limit, n int64
}

func (w *budgetWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.limit-w.n {
		return 0, ErrLimit
	}
	n, err := w.w.Write(p)
	w.n += int64(n)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	return n, err
}

func invalidArchive(err error) error {
	return fmt.Errorf("%w: %w", ErrInvalidArchive, err)
}

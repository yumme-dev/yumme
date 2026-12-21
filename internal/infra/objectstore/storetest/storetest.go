// Package storetest 提供对任意 objectstore.Store 实现通用的契约测试。
// 单独成包是为了不让生产二进制通过 objectstore 链接 testing 包；只有测试代码引用本包。
package storetest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/objectstore"
)

// Run 对任意 Store 实现执行同一组行为检查。内存实现和真实存储都必须通过，
// 这样测试里用的内存实现不会悄悄偏离真实语义。newStore 每次返回一个存储和用于
// 隔离本次运行的键前缀。
func Run(t *testing.T, newStore func(t *testing.T) (store objectstore.Store, prefix string)) {
	t.Helper()
	background := context.Background()
	partSize := objectstore.PartSize

	t.Run("往返与长度", func(t *testing.T) {
		store, prefix := newStore(t)
		data := randomBytes(t, 1<<20)
		written, err := store.Put(background, prefix+"a", bytes.NewReader(data))
		if err != nil || written != int64(len(data)) {
			t.Fatalf("Put=%d,%v，期待 %d", written, err, len(data))
		}
		reader, size, err := store.Open(background, prefix+"a")
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		got, err := io.ReadAll(reader)
		if err != nil || size != int64(len(data)) || !bytes.Equal(got, data) {
			t.Fatalf("读回不一致 size=%d err=%v", size, err)
		}
		info, err := store.Stat(background, prefix+"a")
		if err != nil || info.Size != int64(len(data)) || info.Key != prefix+"a" {
			t.Fatalf("Stat=%+v,%v", info, err)
		}
		if info.LastModified.IsZero() || time.Since(info.LastModified) > time.Hour || time.Since(info.LastModified) < -time.Minute {
			t.Fatalf("LastModified 不合理: %v", info.LastModified)
		}
	})

	// 分片边界最容易出错：恰为整片、整片±1、多片，以及 Put 先读入的小块头部（HeadSize）的前后。
	t.Run("分片边界", func(t *testing.T) {
		store, prefix := newStore(t)
		headSize := objectstore.HeadSize
		for _, size := range []int{0, 1, headSize - 1, headSize, headSize + 1, partSize - 1, partSize, partSize + 1, 2 * partSize, 2*partSize + 1} {
			data := randomBytes(t, size)
			key := fmt.Sprintf("%sboundary-%d", prefix, size)
			written, err := store.Put(background, key, bytes.NewReader(data))
			if err != nil || written != int64(size) {
				t.Fatalf("size=%d: Put=%d,%v", size, written, err)
			}
			reader, got, err := store.Open(background, key)
			if err != nil || got != int64(size) {
				t.Fatalf("size=%d: Open=%d,%v", size, got, err)
			}
			hash := sha256.New()
			n, copyErr := io.Copy(hash, reader)
			reader.Close()
			expected := sha256.Sum256(data)
			if copyErr != nil || n != int64(size) || !bytes.Equal(hash.Sum(nil), expected[:]) {
				t.Fatalf("size=%d: 内容不一致 n=%d err=%v", size, n, copyErr)
			}
		}
	})

	t.Run("覆盖已存在的键", func(t *testing.T) {
		store, prefix := newStore(t)
		if _, err := store.Put(background, prefix+"k", bytes.NewReader([]byte("first"))); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Put(background, prefix+"k", bytes.NewReader([]byte("second-value"))); err != nil {
			t.Fatal(err)
		}
		reader, size, err := store.Open(background, prefix+"k")
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		got, _ := io.ReadAll(reader)
		if string(got) != "second-value" || size != int64(len("second-value")) {
			t.Fatalf("覆盖后读到 %q size=%d", got, size)
		}
	})

	t.Run("不存在的对象", func(t *testing.T) {
		store, prefix := newStore(t)
		if _, _, err := store.Open(background, prefix+"missing"); !errors.Is(err, objectstore.ErrNotFound) {
			t.Fatalf("Open 应返回 ErrNotFound: %v", err)
		}
		if _, err := store.Stat(background, prefix+"missing"); !errors.Is(err, objectstore.ErrNotFound) {
			t.Fatalf("Stat 应返回 ErrNotFound: %v", err)
		}
		if err := store.Delete(background, prefix+"missing"); err != nil {
			t.Fatalf("删除不存在的对象应成功: %v", err)
		}
	})

	t.Run("服务端复制", func(t *testing.T) {
		store, prefix := newStore(t)
		// 含空格、加号、中文、百分号的键，覆盖 CopySource 的 URL 编码要求。
		for _, name := range []string{"plain", "with space+plus", "中文名", "percent%25sign"} {
			source := prefix + "src/" + name
			destination := prefix + "dst/" + name
			data := randomBytes(t, partSize+17)
			if _, err := store.Put(background, source, bytes.NewReader(data)); err != nil {
				t.Fatalf("%q: Put: %v", name, err)
			}
			if err := store.Copy(background, source, destination); err != nil {
				t.Fatalf("%q: Copy: %v", name, err)
			}
			// 复制后删除源，目标仍完整。
			if err := store.Delete(background, source); err != nil {
				t.Fatal(err)
			}
			reader, size, err := store.Open(background, destination)
			if err != nil {
				t.Fatalf("%q: 复制目标不可读: %v", name, err)
			}
			got, _ := io.ReadAll(reader)
			reader.Close()
			if size != int64(len(data)) || !bytes.Equal(got, data) {
				t.Fatalf("%q: 复制内容不一致", name)
			}
		}
		// 目标已存在时覆盖。
		source, destination := prefix+"over/src", prefix+"over/dst"
		store.Put(background, source, bytes.NewReader([]byte("new")))
		store.Put(background, destination, bytes.NewReader([]byte("old-longer-value")))
		if err := store.Copy(background, source, destination); err != nil {
			t.Fatal(err)
		}
		reader, _, _ := store.Open(background, destination)
		got, _ := io.ReadAll(reader)
		reader.Close()
		if string(got) != "new" {
			t.Fatalf("覆盖复制后读到 %q", got)
		}
		// 源不存在。
		if err := store.Copy(background, prefix+"nope", prefix+"anywhere"); !errors.Is(err, objectstore.ErrNotFound) {
			t.Fatalf("源不存在应返回 ErrNotFound: %v", err)
		}
		if _, err := store.Stat(background, prefix+"anywhere"); !errors.Is(err, objectstore.ErrNotFound) {
			t.Fatalf("源不存在时不得创建目标: %v", err)
		}
	})

	t.Run("删除后不可见", func(t *testing.T) {
		store, prefix := newStore(t)
		if _, err := store.Put(background, prefix+"d", bytes.NewReader([]byte("x"))); err != nil {
			t.Fatal(err)
		}
		if err := store.Delete(background, prefix+"d"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Stat(background, prefix+"d"); !errors.Is(err, objectstore.ErrNotFound) {
			t.Fatalf("删除后应不存在: %v", err)
		}
		if err := store.Delete(background, prefix+"d"); err != nil {
			t.Fatalf("重复删除应成功: %v", err)
		}
	})

	// 构建下载期间对象被清理的竞态：已打开的读取必须能读完，不得得到半截内容。
	t.Run("已打开的读取不受之后删除影响", func(t *testing.T) {
		store, prefix := newStore(t)
		data := randomBytes(t, partSize+123)
		if _, err := store.Put(background, prefix+"r", bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
		reader, _, err := store.Open(background, prefix+"r")
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		head := make([]byte, 1024)
		if _, err := io.ReadFull(reader, head); err != nil {
			t.Fatal(err)
		}
		if err := store.Delete(background, prefix+"r"); err != nil {
			t.Fatal(err)
		}
		rest, err := io.ReadAll(reader)
		if err != nil || !bytes.Equal(append(head, rest...), data) {
			t.Fatalf("删除后已打开的读取被破坏: err=%v len=%d", err, len(head)+len(rest))
		}
	})

	t.Run("读取失败不留下对象", func(t *testing.T) {
		store, prefix := newStore(t)
		// body 自己返回的任何错误都是失败，包括 io.ErrUnexpectedEOF：net/http 在客户端中途断开时
		// 请求体的 Read 返回的就是它，不能当作“内容到此为止”把截断的内容存成完整对象。
		failures := map[string]error{"自定义错误": errors.New("读取失败"), "意外结束": io.ErrUnexpectedEOF}
		// 先吐出一些数据再失败，覆盖单次上传、跨过头部小块和分片上传三条路径。
		for name, failure := range failures {
			for _, size := range []int{1024, objectstore.HeadSize + 1024, partSize + 1024} {
				body := io.MultiReader(bytes.NewReader(randomBytes(t, size)), failingReader{err: failure})
				key := fmt.Sprintf("%sfail-%s-%d", prefix, name, size)
				if _, err := store.Put(background, key, body); err == nil {
					t.Fatalf("%s size=%d: 读取失败必须让 Put 失败", name, size)
				}
				if _, err := store.Stat(background, key); !errors.Is(err, objectstore.ErrNotFound) {
					t.Fatalf("%s size=%d: 失败的 Put 不得留下对象: %v", name, size, err)
				}
			}
		}
	})

	t.Run("取消的上下文不留下对象", func(t *testing.T) {
		store, prefix := newStore(t)
		ctx, cancel := context.WithCancel(background)
		cancel()
		if _, err := store.Put(ctx, prefix+"c", bytes.NewReader(randomBytes(t, 1024))); err == nil {
			t.Fatal("已取消的上下文必须让 Put 失败")
		}
		if _, err := store.Stat(background, prefix+"c"); !errors.Is(err, objectstore.ErrNotFound) {
			t.Fatalf("取消的 Put 不得留下对象: %v", err)
		}
	})

	t.Run("列表前缀、顺序与分页", func(t *testing.T) {
		store, prefix := newStore(t)
		// 超过单页上限（S3 每页 1000），验证翻页取全。
		const total = 1100
		for i := 0; i < total; i++ {
			if _, err := store.Put(background, fmt.Sprintf("%slist/k%05d", prefix, i), bytes.NewReader([]byte("x"))); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := store.Put(background, prefix+"other", bytes.NewReader([]byte("x"))); err != nil {
			t.Fatal(err)
		}
		var keys []string
		err := store.List(background, prefix+"list/", func(info objectstore.Info) error {
			if info.Size != 1 || info.LastModified.IsZero() {
				return fmt.Errorf("列表项信息不完整: %+v", info)
			}
			keys = append(keys, info.Key)
			return nil
		})
		if err != nil || len(keys) != total {
			t.Fatalf("列出 %d 个，期待 %d，err=%v", len(keys), total, err)
		}
		for i := 1; i < len(keys); i++ {
			if keys[i-1] >= keys[i] {
				t.Fatalf("列表未按键字典序：%q 在 %q 之前", keys[i-1], keys[i])
			}
		}
		stop := errors.New("停止")
		count := 0
		err = store.List(background, prefix+"list/", func(objectstore.Info) error {
			count++
			if count == 3 {
				return stop
			}
			return nil
		})
		if !errors.Is(err, stop) || count != 3 {
			t.Fatalf("回调出错应立即停止并原样返回: count=%d err=%v", count, err)
		}
	})

	// 孤儿回收在遍历回调里删除已返回的对象：删除不得让后续页漏掉或重复对象。
	t.Run("遍历期间删除已返回的对象", func(t *testing.T) {
		store, prefix := newStore(t)
		const total = 1100
		for i := 0; i < total; i++ {
			if _, err := store.Put(background, fmt.Sprintf("%ssweep/k%05d", prefix, i), bytes.NewReader([]byte("x"))); err != nil {
				t.Fatal(err)
			}
		}
		seen := make(map[string]int)
		err := store.List(background, prefix+"sweep/", func(info objectstore.Info) error {
			seen[info.Key]++
			return store.Delete(background, info.Key)
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(seen) != total {
			t.Fatalf("边遍历边删除应取全 %d 个，实际 %d 个", total, len(seen))
		}
		for key, count := range seen {
			if count != 1 {
				t.Fatalf("%s 被返回 %d 次", key, count)
			}
		}
		remaining := 0
		if err := store.List(background, prefix+"sweep/", func(objectstore.Info) error { remaining++; return nil }); err != nil || remaining != 0 {
			t.Fatalf("删除后仍剩 %d 个，err=%v", remaining, err)
		}
	})

	t.Run("可用性检查", func(t *testing.T) {
		store, _ := newStore(t)
		if err := store.Check(background); err != nil {
			t.Fatalf("Check: %v", err)
		}
	})
}

func randomBytes(t *testing.T, size int) []byte {
	t.Helper()
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	return data
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

package objectstore_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/objectstore"
)

const (
	fakeBucket = "yumme-fake"
	fakeXMLNS  = `xmlns="http://s3.amazonaws.com/doc/2006-03-01/"`
)

// fakeS3 只实现适配层用到的少数 S3 操作（单次上传、分片三件套、服务端复制、删除），
// 让不设置 TEST_OBJECT_STORE_* 的默认 go test 也能验证请求的构造：分片顺序、中途失败时的 Abort、
// CopySource 的编码。语义细节以 storetest 契约测试在真实存储上的结果为准，这里不模拟。
type fakeS3 struct {
	mu            sync.Mutex
	objects       map[string][]byte
	uploads       map[string]*fakeUpload
	nextUpload    int
	putObjects    int
	initiated     int
	uploadedParts int
	completed     int
	aborted       int
	copySources   []string
}

type fakeUpload struct {
	key   string
	parts map[int][]byte
}

type fakeCounters struct {
	putObjects, initiated, uploadedParts, completed, aborted, openUploads int
	copySources                                                           []string
}

func newFakeS3(t *testing.T) (*fakeS3, *objectstore.S3) {
	t.Helper()
	fake := &fakeS3{objects: map[string][]byte{}, uploads: map[string]*fakeUpload{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	store, err := objectstore.NewS3(objectstore.Config{Endpoint: server.URL, Bucket: fakeBucket, AccessKey: "ak", SecretKey: "sk", AllowLocalHTTP: true, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return fake, store
}

func (f *fakeS3) counters() fakeCounters {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fakeCounters{f.putObjects, f.initiated, f.uploadedParts, f.completed, f.aborted, len(f.uploads), append([]string(nil), f.copySources...)}
}

func (f *fakeS3) object(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.objects[key]
	return data, ok
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := strings.TrimPrefix(r.URL.Path, "/"+fakeBucket+"/")
	query := r.URL.Query()
	notFound := func(code string) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintf(w, `<Error><Code>%s</Code><Message>missing</Message></Error>`, code)
	}
	switch {
	case r.Method == http.MethodPost && query.Has("uploads"):
		f.initiated++
		f.nextUpload++
		id := fmt.Sprintf("upload-%d", f.nextUpload)
		f.uploads[id] = &fakeUpload{key: key, parts: map[int][]byte{}}
		fmt.Fprintf(w, `<InitiateMultipartUploadResult %s><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, fakeXMLNS, fakeBucket, key, id)
	case r.Method == http.MethodPut && query.Has("partNumber"):
		data, _ := io.ReadAll(r.Body)
		upload := f.uploads[query.Get("uploadId")]
		if upload == nil {
			notFound("NoSuchUpload")
			return
		}
		number, _ := strconv.Atoi(query.Get("partNumber"))
		upload.parts[number] = data
		f.uploadedParts++
		w.Header().Set("ETag", fmt.Sprintf(`"part-%d"`, number))
	case r.Method == http.MethodPost && query.Has("uploadId"):
		id := query.Get("uploadId")
		upload := f.uploads[id]
		if upload == nil {
			notFound("NoSuchUpload")
			return
		}
		numbers := make([]int, 0, len(upload.parts))
		for number := range upload.parts {
			numbers = append(numbers, number)
		}
		sort.Ints(numbers)
		var assembled []byte
		for _, number := range numbers {
			assembled = append(assembled, upload.parts[number]...)
		}
		f.objects[upload.key] = assembled
		delete(f.uploads, id)
		f.completed++
		fmt.Fprintf(w, `<CompleteMultipartUploadResult %s><Location>http://fake/%s</Location><Bucket>%s</Bucket><Key>%s</Key><ETag>"complete"</ETag></CompleteMultipartUploadResult>`, fakeXMLNS, key, fakeBucket, key)
	case r.Method == http.MethodDelete && query.Has("uploadId"):
		delete(f.uploads, query.Get("uploadId"))
		f.aborted++
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut && r.Header.Get("x-amz-copy-source") != "":
		raw := r.Header.Get("x-amz-copy-source")
		f.copySources = append(f.copySources, raw)
		decoded, err := url.PathUnescape(raw)
		if err != nil {
			notFound("InvalidArgument")
			return
		}
		data, ok := f.objects[strings.TrimPrefix(decoded, fakeBucket+"/")]
		if !ok {
			notFound("NoSuchKey")
			return
		}
		f.objects[key] = bytes.Clone(data)
		fmt.Fprint(w, `<CopyObjectResult><ETag>"copy"</ETag><LastModified>2026-01-01T00:00:00.000Z</LastModified></CopyObjectResult>`)
	case r.Method == http.MethodPut:
		data, _ := io.ReadAll(r.Body)
		f.objects[key] = data
		f.putObjects++
		w.Header().Set("ETag", `"put"`)
	default:
		http.Error(w, "not implemented", http.StatusNotImplemented)
	}
}

type failingBody struct{ err error }

func (f failingBody) Read([]byte) (int, error) { return 0, f.err }

func randomData(t *testing.T, size int) []byte {
	t.Helper()
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	return data
}

// 分片必须按序号顺序上传并按序号顺序合并，且不留下未完成的分片上传。
func TestS3PutMultipartUploadsEveryPartInOrder(t *testing.T) {
	fake, store := newFakeS3(t)
	data := randomData(t, 2*objectstore.PartSize+(1<<20))
	written, err := store.Put(context.Background(), "source/big", bytes.NewReader(data))
	if err != nil || written != int64(len(data)) {
		t.Fatalf("Put=%d,%v，期待 %d", written, err, len(data))
	}
	got, ok := fake.object("source/big")
	counters := fake.counters()
	if !ok || sha256.Sum256(got) != sha256.Sum256(data) {
		t.Fatalf("合并后的内容与写入不一致: 存在=%v 长度=%d", ok, len(got))
	}
	if counters.initiated != 1 || counters.uploadedParts != 3 || counters.completed != 1 || counters.aborted != 0 || counters.openUploads != 0 || counters.putObjects != 0 {
		t.Fatalf("分片上传的请求序列不符: %+v", counters)
	}
}

// 读 body 中途失败时必须终止分片上传，否则未完成的分片会一直占用存储且对列表不可见。
func TestS3PutAbortsMultipartUploadWhenBodyFails(t *testing.T) {
	fake, store := newFakeS3(t)
	boom := errors.New("客户端断开")
	body := io.MultiReader(bytes.NewReader(randomData(t, objectstore.PartSize+(4<<20))), failingBody{boom})
	if _, err := store.Put(context.Background(), "source/broken", body); !errors.Is(err, boom) {
		t.Fatalf("应原样返回 body 的错误: %v", err)
	}
	counters := fake.counters()
	if _, exists := fake.object("source/broken"); exists {
		t.Fatal("失败的上传不得留下对象")
	}
	if counters.initiated != 1 || counters.uploadedParts != 1 || counters.completed != 0 || counters.aborted != 1 || counters.openUploads != 0 {
		t.Fatalf("失败后必须终止分片上传且没有未完成的上传残留: %+v", counters)
	}
}

// net/http 在客户端中途断开时，请求体的 Read 返回的是 io.ErrUnexpectedEOF。它必须被当作失败，
// 不能当作“内容到此为止”把截断的内容存成完整对象（io.ReadFull 无法区分这两种情形）。
func TestS3PutTreatsBodyUnexpectedEOFAsFailure(t *testing.T) {
	for name, size := range map[string]int{"单次上传": 5, "跨过头部小块": objectstore.HeadSize + 10, "分片上传": objectstore.PartSize + 10} {
		t.Run(name, func(t *testing.T) {
			fake, store := newFakeS3(t)
			body := io.MultiReader(bytes.NewReader(randomData(t, size)), failingBody{io.ErrUnexpectedEOF})
			if _, err := store.Put(context.Background(), "source/truncated", body); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("截断的 body 必须让 Put 失败: %v", err)
			}
			counters := fake.counters()
			if _, exists := fake.object("source/truncated"); exists || counters.putObjects != 0 || counters.completed != 0 || counters.openUploads != 0 {
				t.Fatalf("截断的上传不得写入对象或留下未完成的上传: %+v", counters)
			}
		})
	}
}

// CopySource 形如 bucket/key，必须按段做 URL 编码；含空格、加号、中文、百分号的键最容易写错。
func TestS3CopyEncodesSourceKey(t *testing.T) {
	fake, store := newFakeS3(t)
	ctx := context.Background()
	for _, name := range []string{"with space+plus", "中文名", "percent%25sign", "dir/a b/c"} {
		source, destination := "source/"+name, "destination/"+name
		if _, err := store.Put(ctx, source, strings.NewReader("data")); err != nil {
			t.Fatalf("%q: Put: %v", name, err)
		}
		if err := store.Copy(ctx, source, destination); err != nil {
			t.Fatalf("%q: Copy: %v", name, err)
		}
		if got, ok := fake.object(destination); !ok || string(got) != "data" {
			t.Fatalf("%q: 复制后目标内容=%q 存在=%v", name, got, ok)
		}
		raw := fake.counters().copySources
		last := raw[len(raw)-1]
		if strings.ContainsAny(last, " 中文") || strings.Count(last, "/") != strings.Count(fakeBucket+"/"+source, "/") {
			t.Fatalf("%q: CopySource 必须逐段编码且保留路径分隔符: %q", name, last)
		}
		if decoded, _ := url.PathUnescape(last); decoded != fakeBucket+"/"+source {
			t.Fatalf("%q: CopySource 解码后应为 %q，实际 %q", name, fakeBucket+"/"+source, decoded)
		}
	}
	// 源不存在时返回 ErrNotFound，且不创建目标。
	if err := store.Copy(ctx, "source/missing", "destination/missing"); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("源不存在应返回 ErrNotFound: %v", err)
	}
}

package testkit

import (
	"bytes"
	"context"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/objectstore"
)

// MemoryObjectStore 是 objectstore.Store 的内存实现，只用于测试，语义与真实存储一致：
// Put 完成后才可见、Open 读到的是打开时的内容快照、Delete 幂等、List 按键字典序。
// 与 S3 实现共用 objectstore 的契约测试，避免内存实现悄悄偏离真实语义。
type MemoryObjectStore struct {
	mu      sync.Mutex
	objects map[string]memoryObject
	now     func() time.Time
	// Fail 非空时对应操作返回该错误，用于模拟存储不可用。键为 "put"、"open"、"stat"、"copy"、"delete"、"list"、"check"。
	fail map[string]error
	// failKeys 让针对某个具体对象键的操作失败，用于模拟“只有某个对象坏了”。键为 "操作 对象键"。
	failKeys map[string]error
}

type memoryObject struct {
	data     []byte
	modified time.Time
}

var _ objectstore.Store = (*MemoryObjectStore)(nil)

func NewMemoryObjectStore() *MemoryObjectStore {
	return &MemoryObjectStore{objects: make(map[string]memoryObject), now: time.Now, fail: make(map[string]error), failKeys: make(map[string]error)}
}

// FailKey 让针对指定对象键的指定操作返回 err，其它对象不受影响；传 nil 恢复。
func (m *MemoryObjectStore) FailKey(operation, key string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		delete(m.failKeys, operation+" "+key)
		return
	}
	m.failKeys[operation+" "+key] = err
}

// SetClock 替换对象修改时间的来源，用于构造“已过期”的对象。
func (m *MemoryObjectStore) SetClock(now func() time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.now = now
}

// Fail 让后续指定操作返回 err；传 nil 恢复。
func (m *MemoryObjectStore) Fail(operation string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		delete(m.fail, operation)
		return
	}
	m.fail[operation] = err
}

// Touch 直接设置对象的修改时间，用于测试过期回收。对象不存在时返回 false。
func (m *MemoryObjectStore) Touch(key string, modified time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	object, ok := m.objects[key]
	if !ok {
		return false
	}
	object.modified = modified
	m.objects[key] = object
	return true
}

// Keys 返回当前全部键的有序副本，供测试断言。
func (m *MemoryObjectStore) Keys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := make([]string, 0, len(m.objects))
	for key := range m.objects {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// Data 返回对象内容的副本。
func (m *MemoryObjectStore) Data(key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	object, ok := m.objects[key]
	return bytes.Clone(object.data), ok
}

// PutRaw 绕过 Put 直接写入内容，供测试构造孤儿或损坏的对象。
func (m *MemoryObjectStore) PutRaw(key string, data []byte, modified time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = memoryObject{data: bytes.Clone(data), modified: modified}
}

// failure 返回该操作的整体故障；传入 key 时还会检查针对该对象的故障。
func (m *MemoryObjectStore) failure(operation string, keys ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.fail[operation]; err != nil {
		return err
	}
	for _, key := range keys {
		if err := m.failKeys[operation+" "+key]; err != nil {
			return err
		}
	}
	return nil
}

func (m *MemoryObjectStore) Put(ctx context.Context, key string, body io.Reader) (int64, error) {
	if err := m.failure("put", key); err != nil {
		return 0, err
	}
	if key == "" || body == nil {
		return 0, objectstore.ErrInvalid
	}
	// 先读完再原子可见：读取中途出错或 ctx 取消不留下任何对象。
	var buffer bytes.Buffer
	if _, err := io.Copy(&buffer, contextReader{ctx: ctx, reader: body}); err != nil {
		return 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = memoryObject{data: buffer.Bytes(), modified: m.now()}
	return int64(buffer.Len()), nil
}

func (m *MemoryObjectStore) Open(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if err := m.failure("open", key); err != nil {
		return nil, 0, err
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	object, ok := m.objects[key]
	if !ok {
		return nil, 0, objectstore.ErrNotFound
	}
	// 返回打开时的快照：之后的覆盖和删除不影响已打开的读取。
	snapshot := bytes.Clone(object.data)
	return io.NopCloser(bytes.NewReader(snapshot)), int64(len(snapshot)), nil
}

func (m *MemoryObjectStore) Stat(ctx context.Context, key string) (objectstore.Info, error) {
	if err := m.failure("stat", key); err != nil {
		return objectstore.Info{}, err
	}
	if err := ctx.Err(); err != nil {
		return objectstore.Info{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	object, ok := m.objects[key]
	if !ok {
		return objectstore.Info{}, objectstore.ErrNotFound
	}
	return objectstore.Info{Key: key, Size: int64(len(object.data)), LastModified: object.modified}, nil
}

func (m *MemoryObjectStore) Copy(ctx context.Context, source, destination string) error {
	if err := m.failure("copy", source, destination); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	object, ok := m.objects[source]
	if !ok {
		return objectstore.ErrNotFound
	}
	m.objects[destination] = memoryObject{data: bytes.Clone(object.data), modified: m.now()}
	return nil
}

func (m *MemoryObjectStore) Delete(ctx context.Context, key string) error {
	if err := m.failure("delete", key); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

func (m *MemoryObjectStore) List(ctx context.Context, prefix string, fn func(objectstore.Info) error) error {
	if err := m.failure("list"); err != nil {
		return err
	}
	m.mu.Lock()
	infos := make([]objectstore.Info, 0, len(m.objects))
	for key, object := range m.objects {
		if strings.HasPrefix(key, prefix) {
			infos = append(infos, objectstore.Info{Key: key, Size: int64(len(object.data)), LastModified: object.modified})
		}
	}
	m.mu.Unlock()
	sort.Slice(infos, func(i, j int) bool { return infos[i].Key < infos[j].Key })
	for _, info := range infos {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(info); err != nil {
			return err
		}
	}
	return nil
}

func (m *MemoryObjectStore) Check(ctx context.Context) error {
	if err := m.failure("check"); err != nil {
		return err
	}
	return ctx.Err()
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(buffer []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(buffer)
}

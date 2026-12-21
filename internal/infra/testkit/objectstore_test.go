package testkit

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/objectstore"
	"github.com/yumme-dev/yumme/internal/infra/objectstore/storetest"
)

// 内存实现必须通过与真实存储同一组契约测试，否则依赖它的领域测试没有意义。
func TestMemoryObjectStoreContract(t *testing.T) {
	storetest.Run(t, func(*testing.T) (objectstore.Store, string) {
		return NewMemoryObjectStore(), "test/"
	})
}

func TestMemoryObjectStoreHelpers(t *testing.T) {
	store := NewMemoryObjectStore()
	ctx := context.Background()
	past := time.Now().Add(-48 * time.Hour)
	store.PutRaw("a", []byte("old"), past)
	info, err := store.Stat(ctx, "a")
	if err != nil || !info.LastModified.Equal(past) {
		t.Fatalf("PutRaw 应保留指定的修改时间: %+v %v", info, err)
	}
	if !store.Touch("a", past.Add(time.Hour)) || store.Touch("missing", past) {
		t.Fatal("Touch 只应对存在的对象返回 true")
	}
	boom := errors.New("注入的故障")
	store.Fail("open", boom)
	if _, _, err := store.Open(ctx, "a"); !errors.Is(err, boom) {
		t.Fatalf("注入的故障应原样返回: %v", err)
	}
	store.Fail("open", nil)
	if _, _, err := store.Open(ctx, "a"); err != nil {
		t.Fatalf("清除故障后应恢复: %v", err)
	}
	if got := store.Keys(); len(got) != 1 || got[0] != "a" {
		t.Fatalf("Keys=%v", got)
	}
}

// FailKey 只让指定对象上的指定操作失败，其它对象不受影响。每个操作都必须按对象键生效，
// 否则下一个依赖“只有某个对象坏了”的测试会悄悄失去效果。
func TestMemoryObjectStoreFailKeyAppliesToEveryOperation(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("注入的故障")
	store := NewMemoryObjectStore()
	store.PutRaw("bad", []byte("x"), time.Now())
	store.PutRaw("good", []byte("y"), time.Now())
	for _, operation := range []string{"put", "open", "stat", "copy", "delete"} {
		store.FailKey(operation, "bad", boom)
	}
	if _, err := store.Put(ctx, "bad", bytes.NewReader([]byte("z"))); !errors.Is(err, boom) {
		t.Errorf("put: %v", err)
	}
	if _, _, err := store.Open(ctx, "bad"); !errors.Is(err, boom) {
		t.Errorf("open: %v", err)
	}
	if _, err := store.Stat(ctx, "bad"); !errors.Is(err, boom) {
		t.Errorf("stat: %v", err)
	}
	if err := store.Copy(ctx, "bad", "elsewhere"); !errors.Is(err, boom) {
		t.Errorf("copy（源）: %v", err)
	}
	if err := store.Copy(ctx, "good", "bad"); !errors.Is(err, boom) {
		t.Errorf("copy（目标）: %v", err)
	}
	if err := store.Delete(ctx, "bad"); !errors.Is(err, boom) {
		t.Errorf("delete: %v", err)
	}
	if _, err := store.Put(ctx, "other", bytes.NewReader([]byte("z"))); err != nil {
		t.Errorf("其它对象不应受影响: %v", err)
	}
	if _, _, err := store.Open(ctx, "good"); err != nil {
		t.Errorf("其它对象不应受影响: %v", err)
	}
}

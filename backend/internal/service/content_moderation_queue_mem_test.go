package service

import (
	"runtime"
	"testing"
)

// The async queue is allocated at startup with maxContentModerationQueueSize
// slots. With by-value tasks that buffer was about 27 MB of live heap on every
// process, moderation on or off; with pointers it is 8 bytes per slot.
func TestContentModerationQueueBufferIsPointerSized(t *testing.T) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	svc := NewContentModerationService(nil, nil, nil, nil, nil, nil, nil, nil)
	runtime.ReadMemStats(&after)
	// v0.2.26 replaced the eager pointer queue with a lazy by-value queue that
	// starts unallocated and grows on demand from 64 slots, so a service that
	// never sees a burst reserves nothing. That supersedes the downstream
	// pointer-queue fix (7348b97cb1): the idle reservation is now zero, which
	// is stricter than the old 0.8 MB bound.
	if q := svc.asyncQueueOf(); q != nil {
		t.Fatalf("queue allocated before the first enqueue: cap %d, want nil", cap(q))
	}
	allocated := after.TotalAlloc - before.TotalAlloc
	limit := uint64(1 << 20)
	if allocated > limit {
		t.Fatalf("NewContentModerationService allocated %d bytes, want at most %d", allocated, limit)
	}
	runtime.KeepAlive(svc)
}

package notify

import (
	"sync"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

// TestDispatcherEmitConcurrentWithCloseDoesNotPanic 回归：Emit 与 Close 并发时
// 不得向已关闭的队列发送（send on closed channel），Close 之后 Emit 也应安全返回。
func TestDispatcherEmitConcurrentWithCloseDoesNotPanic(t *testing.T) {
	for round := 0; round < 2000; round++ {
		// 不启动 worker，避免触发真实投递；队列容量小，覆盖队列满的分支。
		d := &Dispatcher{store: &storage.Store{}, queue: make(chan Event, 8)}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for n := 0; n < 8; n++ {
			wg.Go(func() {
				defer func() {
					if p := recover(); p != nil {
						t.Errorf("round %d: Emit panicked: %v", round, p)
					}
				}()
				<-start
				d.Emit(Event{Type: "test"})
			})
		}
		wg.Go(func() {
			<-start
			d.Close()
		})
		close(start)
		wg.Wait()
		if t.Failed() {
			return
		}
		d.Emit(Event{Type: "after-close"})
	}
}

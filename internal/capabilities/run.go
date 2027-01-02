package capabilities

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sbot5/soyo/internal/infra"
)

// Run 只属于一趟执行。后台任务写完结单记录后才关闭 done。
type Run struct {
	since  time.Time
	cancel context.CancelFunc
	acted  atomic.Bool
	step   atomic.Value // 在做什么
	words  string
	said   chan string   // 每想完一步说的话
	done   chan struct{} // 关上以后，才能读取结果
	took   time.Duration
	tokens int
	err    error
	finish func()
	more   chan addition
}

func Prompt(acp *infra.ACP, id string, group int64, blocks []infra.Block, limit time.Duration, search chan<- struct{}) *Run {
	r := &Run{said: make(chan string, 100)}
	r.start(limit, func(ctx context.Context) error {
		return r.speak(ctx, acp, id, group, blocks, search)
	})
	return r
}

func (r *Run) Acted() bool           { return r.acted.Load() }
func (r *Run) Speech() <-chan string { return r.said }

func (r *Run) Outcome() (int, error) {
	<-r.done
	return r.tokens, r.err
}

func (r *Run) Cancel() <-chan struct{} {
	r.cancel()
	return r.done
}

func (r *Run) Over() bool {
	if r == nil { // 历史任务没有在途执行。
		return true
	}
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

func (r *Run) elapsed() time.Duration {
	if r == nil {
		return 0
	}
	if r.Over() {
		return r.took
	}
	return time.Since(r.since)
}

func (r *Run) start(limit time.Duration, work func(context.Context) error) {
	ctx := context.Background()
	if limit == 0 { // 工具开发分步计时，等核心确认不占开发时间。
		ctx, r.cancel = context.WithCancel(ctx)
	} else {
		ctx, r.cancel = context.WithTimeout(ctx, limit)
	}
	r.since, r.done = time.Now(), make(chan struct{})
	r.step.Store("开始")
	go func() {
		if r.said != nil {
			defer close(r.said)
		}
		defer close(r.done)
		defer r.cancel()
		err := work(ctx)
		r.err = err
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			r.err = ctx.Err()
		}
		r.took = time.Since(r.since)
		if r.finish != nil {
			r.finish()
		}
	}()
}

func (r *Run) speak(ctx context.Context, acp *infra.ACP, id string, group int64, blocks []infra.Block, searches chan<- struct{}) (err error) {
	r.words = ""
	r.tokens, err = acp.Prompt(ctx, id, blocks, func(title string, search bool) {
		r.acted.Store(true)
		if search && searches != nil {
			// ACP 读循环由多个会话共用，超出上限的重复通知不必排队。
			select {
			case searches <- struct{}{}:
			default:
			}
		}
		title, _, _ = strings.Cut(title, "\n")
		log.Printf("聊天 %d 在做：%s", group, title)
		r.step.Store(title)
	}, func(text string) {
		if r.said == nil {
			r.words += text + "\n"
			return
		}
		select {
		case r.said <- text:
		case <-ctx.Done():
		}
	})
	return err
}

func wait(ctx context.Context, ready <-chan struct{}) error {
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

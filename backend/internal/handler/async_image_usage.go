package handler

import (
	"context"
	"sync"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type asyncImageUsageCollectorContextKey struct{}

type asyncCollectedUsageTask struct {
	task    service.UsageRecordTask
	abandon func()
}

type asyncImageUsageCollector struct {
	mu        sync.Mutex
	collected []asyncCollectedUsageTask
}

func withAsyncImageUsageCollector(ctx context.Context) (context.Context, *asyncImageUsageCollector) {
	if ctx == nil {
		ctx = context.Background()
	}
	collector := &asyncImageUsageCollector{}
	return context.WithValue(ctx, asyncImageUsageCollectorContextKey{}, collector), collector
}

func collectAsyncImageUsageTask(ctx context.Context, task service.UsageRecordTask, abandon func()) bool {
	if ctx == nil || task == nil {
		return false
	}
	collector, _ := ctx.Value(asyncImageUsageCollectorContextKey{}).(*asyncImageUsageCollector)
	if collector == nil {
		return false
	}
	collector.mu.Lock()
	collector.collected = append(collector.collected, asyncCollectedUsageTask{
		task:    task,
		abandon: abandon,
	})
	collector.mu.Unlock()
	return true
}

func (c *asyncImageUsageCollector) takeTasks() []service.UsageRecordTask {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	items := c.collected
	c.collected = nil
	c.mu.Unlock()
	if len(items) == 0 {
		return nil
	}
	out := make([]service.UsageRecordTask, 0, len(items))
	for _, item := range items {
		out = append(out, item.task)
	}
	return out
}

func (c *asyncImageUsageCollector) discard() {
	if c == nil {
		return
	}
	c.mu.Lock()
	items := c.collected
	c.collected = nil
	c.mu.Unlock()
	for _, item := range items {
		if item.abandon != nil {
			item.abandon()
		}
	}
}

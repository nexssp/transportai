package ta2a

import (
	"context"
	"time"

	"github.com/nexssp/kernel/xerr"
)

type activeTask struct {
	cancel context.CancelFunc
}

func (t *Transport) recordTaskLocked(task Task) {
	if current, ok := t.tasks[task.ID]; ok && current.Status == TaskStatusCanceled && task.Status != TaskStatusCanceled {
		return
	}
	t.tasks[task.ID] = task
	if task.ContextID != "" {
		t.tasksByContext[task.ContextID] = task.ID
	}
}

func (t *Transport) recordTask(task Task) {
	t.taskMu.Lock()
	defer t.taskMu.Unlock()
	t.recordTaskLocked(task)
}

func (t *Transport) registerActiveTask(id string, cancel context.CancelFunc) *activeTask {
	entry := &activeTask{cancel: cancel}
	t.activeMu.Lock()
	t.activeTasks[id] = entry
	t.activeMu.Unlock()
	return entry
}

func (t *Transport) unregisterActiveTask(id string, entry *activeTask) {
	t.activeMu.Lock()
	if t.activeTasks[id] == entry {
		delete(t.activeTasks, id)
	}
	t.activeMu.Unlock()
}

func (t *Transport) cancelActiveTask(id string) {
	t.activeMu.Lock()
	entry := t.activeTasks[id]
	t.activeMu.Unlock()
	if entry != nil {
		entry.cancel()
	}
}

func (t *Transport) Get(_ context.Context, id string) (Task, error) {
	t.taskMu.RLock()
	defer t.taskMu.RUnlock()

	task, ok := t.tasks[id]
	if !ok {
		return Task{}, xerr.NotFound("task not found: " + id)
	}

	return task, nil
}

func (t *Transport) Cancel(ctx context.Context, id string) error {
	t.taskMu.Lock()
	task, ok := t.tasks[id]
	if !ok {
		t.taskMu.Unlock()
		return xerr.NotFound("task not found: " + id)
	}

	newlyCanceled := task.Status != TaskStatusCanceled
	if newlyCanceled {
		task.Transitions = append(task.Transitions, StateTransition{
			From:      task.Status,
			To:        TaskStatusCanceled,
			Timestamp: time.Now().UTC(),
			Reason:    reasonTaskCanceled,
		})
		task.Transitions = trimTransitions(task.Transitions)
		task.Status = TaskStatusCanceled
		task.State = string(TaskStatusCanceled)
		t.tasks[id] = task
	}
	t.taskMu.Unlock()

	t.cancelActiveTask(id)

	if newlyCanceled && task.CallbackURL != "" {
		go t.dispatchWebhook(ctx, task.CallbackURL, task)
	}

	return nil
}

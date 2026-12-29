package main

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"
)

type taskSnapshot struct {
	ID string `json:"id"`
	transferRequest
	State    string `json:"state"`
	Error    string `json:"error,omitempty"`
	Started  int64  `json:"started_ms"`
	Finished int64  `json:"finished_ms,omitempty"`
	TransferProgress
}

type transferTask struct {
	conn    *SftpConnection
	channel transferChannel
	// All fields below are protected by the registry lock.
	result taskSnapshot
}

type taskRegistry struct {
	mu   sync.Mutex
	next uint64
	jobs map[string]*transferTask
}

var tasks taskRegistry

func (reg *taskRegistry) submit(conn *SftpConnection, requests []transferRequest) ([]string, error) {
	if conn == nil || conn.sftpCli == nil {
		return nil, errors.New("not connected")
	}
	if len(requests) == 0 {
		return nil, errors.New("empty batch")
	}
	for i, r := range requests {
		if err := r.validate(); err != nil {
			return nil, fmt.Errorf("item %d: %w", i, err)
		}
	}
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.jobs == nil {
		reg.jobs = make(map[string]*transferTask)
	}
	ids := make([]string, len(requests))
	for i, r := range requests {
		reg.next++
		id := strconv.FormatUint(reg.next, 10)
		job := &transferTask{conn: conn, result: taskSnapshot{ID: id, transferRequest: r, State: "scanning", Started: time.Now().UnixMilli()}}
		reg.jobs[id] = job
		ids[i] = id
		go reg.execute(job)
	}
	return ids, nil
}

func (reg *taskRegistry) execute(job *transferTask) {
	engine := transferEngine{client: job.conn.sftpCli, progress: &job.channel}
	err := engine.run(job.result.transferRequest)
	reg.mu.Lock()
	defer reg.mu.Unlock()
	job.channel.finishTransfer()
	job.conn = nil
	job.result.Finished = time.Now().UnixMilli()
	switch {
	case err == nil:
		job.result.State = "completed"
	case job.channel.isCancelled():
		job.result.State = "cancelled"
	default:
		job.result.State = "failed"
		job.result.Error = err.Error()
	}
}

func (job *transferTask) snapshot() taskSnapshot {
	out := job.result
	job.channel.progressMutex.Lock()
	out.TransferProgress = job.channel.transferProgress
	job.channel.progressMutex.Unlock()
	if out.State == "scanning" && out.Active {
		out.State = "running"
	}
	out.Active = out.Finished == 0
	return out
}

func (reg *taskRegistry) list() []taskSnapshot {
	reg.mu.Lock()
	out := make([]taskSnapshot, 0, len(reg.jobs))
	for _, job := range reg.jobs {
		out = append(out, job.snapshot())
	}
	reg.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].ID, out[j].ID
		if len(a) != len(b) {
			return len(a) < len(b)
		}
		return a < b
	})
	return out
}

func (job *transferTask) cancel() {
	if job.result.Finished != 0 {
		return
	}
	job.result.State = "cancelling"
	job.channel.cancelFlag.Store(true)
}

func (reg *taskRegistry) cancelConnection(conn *SftpConnection) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for _, job := range reg.jobs {
		if job.conn == conn {
			job.cancel()
		}
	}
}

func (reg *taskRegistry) action(id, op string) (taskSnapshot, error) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	job, found := reg.jobs[id]
	if !found {
		return taskSnapshot{}, errors.New("unknown task id")
	}
	switch op {
	case "cancel":
		job.cancel()
	case "forget":
		if job.result.Finished == 0 {
			return taskSnapshot{}, errors.New("task still active")
		}
		delete(reg.jobs, id)
	case "get":
	default:
		return taskSnapshot{}, errors.New("unknown action")
	}
	return job.snapshot(), nil
}

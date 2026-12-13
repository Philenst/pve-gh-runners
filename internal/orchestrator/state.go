package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// The state file lets a restart pick up where it left off: unclaimed JIT
// configs keep working and queued jobs are not forgotten (GitHub does not
// redeliver webhooks). It holds JIT configs, so it is written 0600.

type savedInstance struct {
	Instance
	Hostname   string `json:"hostname"`
	JIT        string `json:"jit,omitempty"`
	FetchIP    string `json:"fetch_ip,omitempty"`
	Cloned     bool   `json:"cloned"`
	JobAttempt int    `json:"job_attempt"`
}

type savedState struct {
	Version    int                    `json:"version"`
	Instances  []savedInstance        `json:"instances"`
	Backlog    []*backlogJob          `json:"backlog"`
	Spawned    []*backlogJob          `json:"spawned"`
	Done       map[int64]time.Time    `json:"done"`
	Registered map[int64]registration `json:"registered"`
}

func (o *Orchestrator) snapshot() ([]byte, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	s := savedState{Version: 2, Done: o.done, Registered: o.registered}
	for _, in := range o.instances {
		s.Instances = append(s.Instances, savedInstance{Instance: *in, Hostname: in.Hostname, JIT: in.jit,
			FetchIP: in.fetchIP, Cloned: in.cloned, JobAttempt: in.jobAttempt})
	}
	// Jobs whose provisioning has not got a VMID yet would otherwise be lost.
	for in := range o.pending {
		if b := o.spawned[in.JobID]; b != nil {
			c := *b
			c.SpawnedAt = time.Time{}
			s.Backlog = append(s.Backlog, &c)
		}
	}
	for _, b := range o.backlog {
		s.Backlog = append(s.Backlog, b)
	}
	for _, b := range o.spawned {
		s.Spawned = append(s.Spawned, b)
	}
	return json.Marshal(s)
}

func (o *Orchestrator) saveState() {
	path := o.cfg.StateFile
	if path == "" {
		return
	}
	o.saveMu.Lock()
	defer o.saveMu.Unlock()
	data, err := o.snapshot()
	if err != nil {
		o.log.Error("encode state", "err", err)
		return
	}
	if bytes.Equal(data, o.lastSaved) {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		o.log.Error("write state file", "path", tmp, "err", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		o.log.Error("write state file", "path", path, "err", err)
		return
	}
	o.lastSaved = data
}

func (o *Orchestrator) saveLoop(ctx context.Context) {
	defer o.wg.Done()
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			o.saveState()
		}
	}
}

func (o *Orchestrator) loadState() {
	path := o.cfg.StateFile
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		o.log.Warn("cannot create state directory", "err", err)
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		o.log.Error("read state file; starting empty", "path", path, "err", err)
		return
	}
	var s savedState
	if err := json.Unmarshal(raw, &s); err != nil {
		o.log.Error("corrupt state file; starting empty", "path", path, "err", err)
		return
	}
	if s.Version != 2 {
		o.log.Warn("state file from an older version; starting empty (existing containers are adopted)", "path", path)
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, si := range s.Instances {
		in := new(Instance)
		*in = si.Instance
		in.Hostname, in.jit, in.cloned, in.jobAttempt, in.fetchIP = si.Hostname, si.JIT, si.Cloned, si.JobAttempt, si.FetchIP
		if in.VMID == 0 {
			continue
		}
		switch {
		case in.jit != "" && in.State == StateRunning:
			o.byHost[in.Hostname] = in // inside the re-fetch grace period
		case in.jit != "":
			// Still waiting for the container to claim its config (it retries for minutes).
			in.State = StateBooting
			o.byHost[in.Hostname] = in
		case in.State != StateRunning:
			// Interrupted mid-way (provisioning, draining, or booting without a
			// config); the reconciler judges it, and requeues its job if needed.
			in.State = StateBooting
			if in.Started.IsZero() {
				in.Started = time.Now() // give /cluster/resources time to catch up
			}
		}
		o.instances[in.VMID] = in
	}
	for _, b := range s.Backlog {
		o.backlog[b.ID] = b
	}
	for id, t := range s.Done {
		o.done[id] = t
	}
	for id, r := range s.Registered {
		o.registered[id] = r
	}
	for _, b := range s.Spawned {
		if _, dup := o.backlog[b.ID]; dup {
			continue
		}
		if o.hasRunnerForLocked(b.ID) {
			o.spawned[b.ID] = b
		} else {
			b.SpawnedAt = time.Time{}
			o.backlog[b.ID] = b // its runner was lost with the crash
		}
	}
	o.lastSaved = raw
	o.log.Info("restored state", "instances", len(o.instances), "backlog", len(o.backlog))
}

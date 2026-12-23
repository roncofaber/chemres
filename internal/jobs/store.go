package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/roncofaber/chemres/internal/resolver"
)

const TTL = 10 * time.Minute

type Snapshot struct {
	Done     int
	Total    int
	GHSDone  int
	GHSTotal int
	Finished bool
	Results  []resolver.CompoundResult
	Err      error
}

type Job struct {
	mu         sync.Mutex
	total      int
	done       int
	ghsDone    int
	ghsTotal   int
	owner      string
	finished   bool
	results    []resolver.CompoundResult
	err        error
	lastActive time.Time
	Ctx        context.Context
	cancel     context.CancelFunc
}

// Incr doubles as a keepalive: the sweep timer measures idleness from the
// last progress tick, so a long-running batch is never cancelled mid-run.
func (j *Job) Incr() {
	j.mu.Lock()
	j.done++
	j.lastActive = time.Now()
	j.mu.Unlock()
}

// SetGHS records hazard-lookup progress and, like Incr, keeps the job alive.
// Calls may arrive out of order, so the count only moves forward.
func (j *Job) SetGHS(done, total int) {
	j.mu.Lock()
	j.ghsDone = max(j.ghsDone, done)
	j.ghsTotal = total
	j.lastActive = time.Now()
	j.mu.Unlock()
}

// Cancel stops the job's outstanding lookups.
func (j *Job) Cancel() { j.cancel() }

func (j *Job) Finish(results []resolver.CompoundResult, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.results = results
	j.err = err
	j.finished = true
	j.lastActive = time.Now()
	j.cancel()
}

func (j *Job) Snapshot() Snapshot {
	j.mu.Lock()
	defer j.mu.Unlock()
	return Snapshot{
		Done:     j.done,
		Total:    j.total,
		GHSDone:  j.ghsDone,
		GHSTotal: j.ghsTotal,
		Finished: j.finished,
		Results:  j.results,
		Err:      j.err,
	}
}

// Limits on unfinished jobs, per client and across the server.
const (
	maxActivePerOwner = 5
	maxActive         = 50
)

var ErrTooManyJobs = errors.New("too many running jobs")

type Store struct {
	createMu sync.Mutex
	jobs     sync.Map
}

func NewStore() *Store {
	s := &Store{}
	// Sweep goroutine runs for process lifetime; Store is a singleton.
	go func() {
		ticker := time.NewTicker(time.Minute)
		for range ticker.C {
			s.sweepOnce()
		}
	}()
	return s
}

// New registers a job for owner (a client IP), or returns ErrTooManyJobs.
func (s *Store) New(owner string, total int) (string, *Job, error) {
	s.createMu.Lock()
	defer s.createMu.Unlock()
	active, owned := 0, 0
	s.jobs.Range(func(_, v any) bool {
		job := v.(*Job)
		if !job.Snapshot().Finished {
			active++
			if job.owner == owner {
				owned++
			}
		}
		return true
	})
	if active >= maxActive || owned >= maxActivePerOwner {
		return "", nil, ErrTooManyJobs
	}

	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("jobs: rand.Read: %v", err))
	}
	id := hex.EncodeToString(b)
	ctx, cancel := context.WithCancel(context.Background())
	job := &Job{
		total:      total,
		owner:      owner,
		lastActive: time.Now(),
		Ctx:        ctx,
		cancel:     cancel,
	}
	s.jobs.Store(id, job)
	return id, job, nil
}

func (s *Store) Get(id string) (*Job, bool) {
	v, ok := s.jobs.Load(id)
	if !ok {
		return nil, false
	}
	return v.(*Job), true
}

func (s *Store) sweepOnce() {
	now := time.Now()
	s.jobs.Range(func(k, v any) bool {
		job := v.(*Job)
		job.mu.Lock()
		expired := now.Sub(job.lastActive) > TTL
		if expired {
			job.cancel()
		}
		job.mu.Unlock()
		if expired {
			s.jobs.Delete(k)
		}
		return true
	})
}

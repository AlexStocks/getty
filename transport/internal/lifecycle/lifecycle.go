/*
 * Licensed to the Apache Software Foundation (ASF) under one or more
 * contributor license agreements.  See the NOTICE file distributed with
 * this work for additional information regarding copyright ownership.
 * The ASF licenses this file to You under the Apache License, Version 2.0
 * (the "License"); you may not use this file except in compliance with
 * the License.  You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

// Package lifecycle coordinates a single generation of a transport session.
// It never calls the transport, runs user code, or waits while holding mu.
package lifecycle

import (
	"sync"
	"sync/atomic"
)

type State uint32

const (
	Detached State = iota
	Initializing
	Opening
	Active
	Closing
	Closed
	Resetting
)

// Lifecycle must not be copied or reopened. Its zero value rejects work.
type Lifecycle struct {
	state atomic.Uint32
	mu    sync.Mutex
	work  sync.WaitGroup
}

func New() *Lifecycle {
	l := new(Lifecycle)
	l.state.Store(uint32(Initializing))
	return l
}

// State is an observation, not permission to enqueue new work.
func (l *Lifecycle) State() State { return State(l.state.Load()) }
func (l *Lifecycle) transition(from, to State) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.State() != from {
		return false
	}
	l.state.Store(uint32(to))
	return true
}
func (l *Lifecycle) BeginOpen() bool   { return l.transition(Initializing, Opening) }
func (l *Lifecycle) Activate() bool    { return l.transition(Opening, Active) }
func (l *Lifecycle) FinishClose() bool { return l.transition(Closing, Closed) }

func (l *Lifecycle) Stopped() bool {
	s := l.State()
	return s == Detached || s >= Closing
}

func (l *Lifecycle) BeginClose() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.Stopped() {
		return false
	}
	l.state.Store(uint32(Closing))
	return true
}

// TryAcquire pins this generation. Startup callbacks may already write.
// The caller owns any operation-specific prerequisites (e.g. starting a reader).
func (l *Lifecycle) TryAcquire() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.Stopped() {
		return false
	}
	l.work.Add(1)
	return true
}

func (l *Lifecycle) Release() { l.work.Done() }

// AddCleanup runs only under an existing cleanup owner. Seal must follow
// completion of all owners, including a concurrent connection detach.
func (l *Lifecycle) AddCleanup() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.State() == Resetting {
		panic("lifecycle: cleanup after seal")
	}
	l.work.Add(1)
}

// Seal prevents further registration before reset waits for outstanding work.
func (l *Lifecycle) Seal() bool { return l.transition(Closed, Resetting) }

// Wait requires that no new tasks can start while the count is zero.
func (l *Lifecycle) Wait() { l.work.Wait() }

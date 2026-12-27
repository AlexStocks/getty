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

package lifecycle

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestTransitions(t *testing.T) {
	var empty Lifecycle
	if empty.TryAcquire() || empty.BeginOpen() || empty.BeginClose() {
		t.Fatal("detached accepted work")
	}
	for _, at := range []State{Initializing, Opening, Active} {
		l := New()
		if l.Activate() || l.FinishClose() || l.Seal() {
			t.Fatal("skipped startup")
		}
		if at >= Opening && (!l.BeginOpen() || l.BeginOpen()) {
			t.Fatal("opening")
		}
		if at == Active && (!l.Activate() || l.Activate()) {
			t.Fatal("activation")
		}
		if l.State() != at || !l.BeginClose() || l.BeginClose() || l.TryAcquire() || l.BeginOpen() || l.Activate() {
			t.Fatalf("close from %v", at)
		}
		if !l.FinishClose() || !l.Seal() || l.TryAcquire() || l.BeginClose() {
			t.Fatal("reopened old generation")
		}
	}
}
func TestResetWaitsForBothKindsOfWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := New()
		if !l.TryAcquire() {
			t.Fatal("acquire")
		}
		l.BeginClose()
		l.AddCleanup()
		l.FinishClose()
		l.Seal()
		done := make(chan struct{})
		go func() { l.Wait(); close(done) }()
		l.Release()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("forgot cleanup")
		default:
		}
		l.Release()
		<-done
	})
}
func TestConcurrentClose(t *testing.T) {
	l := New()
	var wg sync.WaitGroup
	var wins atomic.Int32
	for range 64 {
		wg.Go(func() {
			if l.BeginClose() {
				wins.Add(1)
			}
			if l.TryAcquire() {
				t.Error("accepted after stop")
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatal(wins.Load())
	}
}
func BenchmarkAdmission(b *testing.B) {
	l := New()
	l.BeginOpen()
	l.Activate()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if l.TryAcquire() {
				l.Release()
			}
		}
	})
}

func TestDrainDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := New()
		l.BeginOpen()
		l.Activate()
		start := time.Now()
		l.Drain(time.Minute, nil)
		if time.Since(start) != 0 || !l.QueueMessage() || !l.QueueMessage() {
			t.Fatal("empty drain waited or blocked queue")
		}
		done := make(chan struct{})
		go func() { l.Drain(time.Second, nil); close(done) }()
		synctest.Wait()
		if l.State() != Draining || l.QueueMessage() || !l.TryAcquire() {
			t.Fatal("wrong admission during drain")
		}
		<-done
		if time.Since(start) != time.Second || l.TryAcquire() {
			t.Fatal("deadline did not reject late worker")
		}
		l.FinishClose()
		l.Seal()
		waited := make(chan struct{})
		go func() { l.Wait(); close(waited) }()
		synctest.Wait()
		select {
		case <-waited:
			t.Fatal("lost running worker")
		default:
		}
		l.Release()
		l.FinishMessage()
		<-waited
		// A discarded or delayed task does not pin Reset.
		l.FinishMessage()
	})
}

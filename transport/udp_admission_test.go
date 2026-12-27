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

package getty

import (
	"bytes"
	"net"
	"testing"
	"time"
)

import (
	log "github.com/AlexStocks/getty/util"
)

type udpAdmissionProbe struct {
	recordingEventListener
	delivered chan any
	oversized int
}

func (p *udpAdmissionProbe) Read(_ Session, data []byte) (any, int, error) {
	if len(data) > 4096 {
		p.oversized++
	}
	if len(data) == 3 {
		return nil, 8, nil
	}
	return bytes.Clone(data), len(data), nil
}

func (p *udpAdmissionProbe) OnMessage(_ Session, v any) {
	p.delivered <- v.(UDPContext).Pkg
}

func newUDPAdmissionProbe(t testing.TB) (*net.UDPConn, *udpAdmissionProbe) {
	t.Helper()
	ln, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	sender, err := net.DialUDP("udp4", nil, ln.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sender.Close() })
	srv := newServer(UDP_ENDPOINT)
	t.Cleanup(srv.Close)
	s := newUDPSession(ln, srv).(*session)
	p := &udpAdmissionProbe{delivered: make(chan any, 3)}
	s.SetReader(p)
	s.SetEventListener(p)
	s.SetMaxMsgLen(4096)
	done := make(chan struct{})
	go func() { defer close(done); _ = s.handleUDPPackage() }()
	t.Cleanup(func() {
		_ = ln.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("UDP reader did not stop")
		}
	})
	return sender, p
}

func TestUDPDatagramAdmission(t *testing.T) {
	sender, p := newUDPAdmissionProbe(t)
	marker := []byte("ready")
	for _, d := range [][]byte{make([]byte, 8192), []byte("abc"), marker} {
		if _, err := sender.Write(d); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case v := <-p.delivered:
		if got, ok := v.([]byte); !ok || !bytes.Equal(got, marker) {
			t.Errorf("expected complete marker, got %T", v)
		}
		if p.oversized != 0 {
			t.Errorf("decoded %d oversized datagrams", p.oversized)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing marker")
	}
}

// Follow each rejected datagram with a valid marker to bound in-flight work.
func BenchmarkUDPRejectOversize(b *testing.B) {
	level := log.GetLoggerLevel()
	if err := log.SetLoggerLevel(log.LoggerLevelFatal); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := log.SetLoggerLevel(level); err != nil {
			b.Error(err)
		}
	})
	sender, p := newUDPAdmissionProbe(b)
	large, marker := make([]byte, 8192), []byte("ready")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := sender.Write(large); err != nil {
			b.Fatal(err)
		}
		if _, err := sender.Write(marker); err != nil {
			b.Fatal(err)
		}
		select {
		case <-p.delivered:
		case <-time.After(3 * time.Second):
			b.Fatal("missing marker")
		}
	}
	b.ReportMetric(float64(p.oversized)/float64(b.N), "decodes/op")
}

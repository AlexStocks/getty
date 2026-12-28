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
	"fmt"
	"io"
	"net"
	"runtime"
)

import (
	gxbytes "github.com/dubbogo/gost/bytes"

	perrors "github.com/pkg/errors"
)

import (
	lc "github.com/AlexStocks/getty/transport/internal/lifecycle"
	log "github.com/AlexStocks/getty/util"
)

func (s *session) readerSnapshot() Reader {
	if r := s.reader.Load(); r != nil {
		return *r
	}
	return nil
}

func (s *session) listenerSnapshot() EventListener {
	s.lock.RLock()
	listener := s.listener
	s.lock.RUnlock()
	return listener
}

func (s *session) readPackage(data []byte) (any, int, error) {
	return s.decode(s.readerSnapshot(), data)
}

// decode runs outside the configuration lock so a codec may replace itself.
func (s *session) decode(reader Reader, data []byte) (pkg any, n int, err error) {
	if reader == nil {
		return nil, 0, perrors.New("session reader is nil")
	}
	s.invokeCallback(func() { pkg, n, err = reader.Read(s, data) })
	return
}

func (s *session) addTask(pkg any) {
	s.lock.RLock()
	lifecycle := s.lifecycle
	endPoint := s.endPoint
	_, tcp := s.Connection.(*gettyTCPConn)
	s.lock.RUnlock()

	if endPoint != nil {
		if pool := endPoint.GetTaskPool(); pool != nil {
			if lifecycle == nil {
				return
			}
			if tcp {
				if !lifecycle.QueueMessage() {
					return
				}
				// A draining session may already have been pruned from the
				// pool when Client.Close interrupts the reader's wait.
				owner, _ := endPoint.(*client)
				pool.AddTaskAlways(func() {
					defer lifecycle.FinishMessage()
					if owner != nil && owner.IsClosed() {
						return
					}
					s.dispatch(lifecycle, pkg)
				})
			} else if !lifecycle.Stopped() {
				pool.AddTaskAlways(func() { s.dispatch(lifecycle, pkg) })
			}
			return
		}
	}
	s.dispatch(lifecycle, pkg)
}

// dispatch always uses the generation captured at submission. Only pooled
// work needs a closure. Listener replacement remains visible until delivery.
func (s *session) dispatch(generation *lc.Lifecycle, pkg any) {
	if generation == nil || !generation.TryAcquire() {
		return
	}
	defer generation.Release()
	listener := s.listenerSnapshot()
	if listener == nil {
		return
	}
	s.invokeCallback(func() { listener.OnMessage(s, pkg) })
	s.IncReadPkgNum()
}

func (s *session) handlePackage() {
	var err error

	defer func() {
		if r := recover(); r != nil {
			const size = 64 << 10
			rBuf := make([]byte, size)
			rBuf = rBuf[:runtime.Stack(rBuf, false)]
			log.Errorf("[session.handlePackage] panic session %s: err=%s\n%s", s.sessionToken(), r, rBuf)
		}
		s.shutdown(err)
	}()

	if _, ok := s.Connection.(*gettyTCPConn); ok {
		if reader := s.readerSnapshot(); reader == nil {
			errStr := fmt.Sprintf("session{name:%s, conn:%#v, reader:%#v}", s.name, s.Connection, reader)
			log.Error(errStr)
			panic(errStr)
		}

		err = s.handleTCPPackage()
	} else if _, ok := s.Connection.(*gettyWSConn); ok {
		err = s.handleWSPackage()
	} else if _, ok := s.Connection.(*gettyUDPConn); ok {
		// #130 item 6: without a reader the datagram loop panics on the first
		// datagram with an obscure nil dereference. Fail with the same
		// configuration error as the TCP branch, naming the real problem.
		if reader := s.readerSnapshot(); reader == nil {
			errStr := fmt.Sprintf("session{name:%s, conn:%#v, reader:%#v}", s.name, s.Connection, reader)
			log.Error(errStr)
			panic(errStr)
		}

		err = s.handleUDPPackage()
	} else {
		panic(fmt.Sprintf("unknown type session{%#v}", s))
	}
}

// handleTCPPackage decodes TCP messages and limits both declared package sizes
// and the unconsumed buffer when the decoder needs more data.
func (s *session) handleTCPPackage() error {
	var (
		ok       bool
		err      error
		netError net.Error
		conn     *gettyTCPConn
		exit     bool
		drain    bool
		bufLen   int
		pkgLen   int
		buf      []byte
		pktBuf   *gxbytes.Buffer
		pkg      any
	)

	pktBuf = gxbytes.NewBuffer(nil)

	// A *tls.Conn is already handshaken when it gets here: a server session's
	// handshake runs under WithServerTlsHandshakeTimeout in startSession, and a
	// client's completes inside tls.DialWithDialer. No handshake is retried in
	// the read loop, so there is a single timeout source per side.
	conn = s.Connection.(*gettyTCPConn)
	for {
		if s.IsClosed() {
			err = nil
			// do not handle the left stream in pktBuf and exit asap.
			// it is impossible packing a package by the left stream.
			break
		}

		bufLen = 0
		for {
			// for clause for the network timeout condition check
			// s.conn.SetReadTimeout(time.Now().Add(s.rTimeout))
			buf = pktBuf.WriteNextBegin(maxReadBufLen)
			bufLen, err = conn.recv(buf)
			if err != nil {
				if netError, ok = perrors.Cause(err).(net.Error); ok && netError.Timeout() {
					break
				}
				if perrors.Cause(err) == io.EOF {
					drain = true
					log.Infof("%s, session.conn read EOF, client send over, session exit", s.sessionToken())
					// A peer's graceful shutdown also needs a replacement connection.
					// Client shutdown removes the reconnect attributes separately.
					err = nil
					exit = true
					if bufLen != 0 {
						// Process the bytes returned with EOF below, then exit
						// without issuing another read on the closed stream.
						log.Infof("%s, session.conn read EOF, while the bufLen(%d) is non-zero.", s.sessionToken(), bufLen)
					}
					break
				}
				if conn.shutdownAbort.Load() {
					return nil
				}
				if conn.streamErr.Load() == nil {
					log.Errorf("%s, [session.conn.read] = error:%+v", s.sessionToken(), perrors.WithStack(err))
				}
				drain = bufLen > 0 && perrors.Cause(err) == ErrCodecStreamBroken
				exit = true
			}
			break
		}
		if bufLen != 0 {
			if _, werr := pktBuf.WriteNextEnd(bufLen); werr != nil {
				log.Warnf("%s, pktBuf.WriteNextEnd(%d) error:%+v", s.sessionToken(), bufLen, perrors.WithStack(werr))
			}
			for pktBuf.Len() > 0 {
				// The read loop pins this generation. Close from the previous
				// OnMessage stops decoding, but a peer EOF still delivers final data.
				if s.lifecycle.Stopped() {
					return nil
				}
				pkg, pkgLen, err = s.readPackage(pktBuf.Bytes())
				// SetMaxMsgLen uses the same lock; use one snapshot for both checks.
				s.lock.RLock()
				maxMsgLen := s.maxMsgLen
				s.lock.RUnlock()
				// for case 3/case 4
				if err == nil && maxMsgLen > 0 {
					if pkgLen > int(maxMsgLen) {
						err = perrors.Errorf("pkgLen %d > session max message len %d", pkgLen, maxMsgLen)
					} else if pkg == nil && pktBuf.Len() > int(maxMsgLen) {
						// Only limit the remainder when decoding stalls. A read batch
						// can contain multiple legal messages whose total exceeds the limit.
						err = perrors.Errorf("incomplete package length %d > session max message len %d", pktBuf.Len(), maxMsgLen)
					}
				}
				if err == nil && pkg != nil && (pkgLen <= 0 || pkgLen > pktBuf.Len()) {
					err = perrors.Errorf("invalid package length %d returned by Reader", pkgLen)
				}
				// handle case 1
				if err != nil {
					log.Warnf("%s, [session.handleTCPPackage] = len{%d}, error:%+v",
						s.sessionToken(), pkgLen, perrors.WithStack(err))
					exit = true
					break
				}
				// handle case 2/case 3
				if pkg == nil {
					break
				}
				// handle case 4
				s.UpdateActive()
				s.addTask(pkg)
				pktBuf.Next(pkgLen)
				// continue to handle case 5
			}
		}
		if exit {
			if drain && err == nil {
				s.lock.RLock()
				limit := s.wait
				var cancel <-chan struct{}
				if c, ok := s.endPoint.(*client); ok {
					cancel = c.done
				}
				s.lock.RUnlock()
				s.lifecycle.Drain(limit, cancel)
			}
			break
		}
	}

	return perrors.WithStack(err)
}

// Empty datagrams are already ignored by both old and new readers. They
// cannot trigger another acknowledgement or consume an application opcode.
// This best-effort control write must not wait behind a user encoder or
// inherit its temporary deadline. A lost ack falls back to the old timeout.
func (s *session) ackUDPProbe(conn *gettyUDPConn, addr *net.UDPAddr) {
	if !s.packetLock.TryRLock() {
		return
	}
	defer s.packetLock.RUnlock()
	if err := conn.refreshWriteDeadline(); err != nil {
		return
	}
	_, _ = conn.conn.WriteToUDP(nil, addr)
}

// get package from udp packet
func (s *session) handleUDPPackage() error {
	var (
		ok       bool
		err      error
		netError net.Error
		conn     *gettyUDPConn
		bufLen   int
		bufp     *[]byte
		buf      []byte
		addr     *net.UDPAddr
		pkgLen   int
		pkg      any
	)

	conn = s.Connection.(*gettyUDPConn)
	defer func() {
		if bufp != nil {
			gxbytes.ReleaseBytes(bufp)
		}
	}()
	for !s.IsClosed() {
		// Use one limit snapshot for the read buffer and this datagram's length check.
		s.lock.RLock()
		maxMsgLen := s.maxMsgLen
		s.lock.RUnlock()
		// Keep a full probe plus one byte even for very small limits. A
		// truncated prefix must never be mistaken for an exact control packet.
		if readBufferSize := max(udpReadBufferSize(maxMsgLen), len(connectPingPackage)+1); len(buf) != readBufferSize {
			if bufp != nil {
				gxbytes.ReleaseBytes(bufp)
			}
			bufp = gxbytes.AcquireBytes(readBufferSize)
			buf = *bufp
		}

		bufLen, addr, err = conn.recv(buf)
		if log.IsDebugEnabled() {
			log.Debugf("conn.read() = bufLen:%d, addr:%#v, err:%+v", bufLen, addr, perrors.WithStack(err))
		}
		if netError, ok = perrors.Cause(err).(net.Error); ok && netError.Timeout() {
			continue
		}
		if err != nil {
			log.Errorf("%s, [session.handleUDPPackage] = len:%d, error:%+v",
				s.sessionToken(), bufLen, perrors.WithStack(err))
			err = perrors.Wrapf(err, "conn.read()")
			break
		}

		if s.lifecycle.Stopped() {
			return nil
		}
		if bufLen == 0 {
			log.Errorf("conn.read() = bufLen:%d, addr:%s, err:%+v", bufLen, addr, perrors.WithStack(err))
			continue
		}

		if bufLen == len(connectPingPackage) && bytes.Equal(connectPingPackage, buf[:bufLen]) {
			if conn.peer == "" {
				s.ackUDPProbe(conn, addr)
			}
			continue
		}

		// Extra space in the read buffer detects oversize even if the OS
		// truncated the datagram. Use the same limit that sized this read.
		if maxMsgLen > 0 && bufLen > int(maxMsgLen) {
			log.Warnf("%s, [session.handleUDPPackage] Message Too Long, bufLen %d, session max message len %d", s.sessionToken(), bufLen, maxMsgLen)
			continue
		}

		pkg, pkgLen, err = s.readPackage(buf[:bufLen])
		if log.IsDebugEnabled() {
			log.Debugf("s.reader.Read() = pkg:%#v, pkgLen:%d, err:%+v", pkg, pkgLen, perrors.WithStack(err))
		}
		if err != nil {
			log.Warnf("%s, [session.handleUDPPackage] = len:%d, error:%+v",
				s.sessionToken(), pkgLen, perrors.WithStack(err))
			continue
		}
		// An incomplete frame cannot borrow bytes from the next datagram.
		if pkg == nil {
			continue
		}
		if pkgLen <= 0 {
			log.Errorf("s.reader.Read() = pkg:%#v, pkgLen:%d, err:%+v", pkg, pkgLen, perrors.WithStack(err))
			continue
		}

		s.UpdateActive()
		s.addTask(UDPContext{Pkg: pkg, PeerAddr: addr})
	}

	return perrors.WithStack(err)
}

// handleWSPackage receives size-limited WebSocket messages and dispatches them
// directly or through the application's decoder.
func (s *session) handleWSPackage() error {
	var (
		ok           bool
		err          error
		netError     net.Error
		length       int
		conn         *gettyWSConn
		pkg          []byte
		unmarshalPkg any
	)

	conn = s.Connection.(*gettyWSConn)
	for !s.IsClosed() {
		// SetMaxMsgLen writes s.maxMsgLen under s.lock; snapshot it the same
		// way so a concurrent update cannot race with the receive loop. Both
		// the receive limit and the decoder check below use this snapshot.
		s.lock.RLock()
		maxMsgLen := s.maxMsgLen
		s.lock.RUnlock()

		pkg, err = conn.recv(maxMsgLen)
		if netError, ok = perrors.Cause(err).(net.Error); ok && netError.Timeout() {
			continue
		}
		if err != nil {
			if conn.shutdownAbort.Load() {
				return nil
			}
			if conn.streamErr.Load() == nil {
				log.Warnf("%s, [session.handleWSPackage] = error:%+v",
					s.sessionToken(), perrors.WithStack(err))
			}
			return perrors.WithStack(err)
		}
		if s.lifecycle.Stopped() {
			return nil
		}
		s.UpdateActive()
		if reader := s.readerSnapshot(); reader != nil {
			unmarshalPkg, length, err = s.decode(reader, pkg)
			if err == nil && maxMsgLen > 0 && length > int(maxMsgLen) {
				err = perrors.Errorf("Message Too Long, length %d, session max message len %d", length, maxMsgLen)
			}
			if err != nil {
				log.Warnf("%s, [session.handleWSPackage] = len:%d, error:%+v",
					s.sessionToken(), length, perrors.WithStack(err))
				continue
			}

			// #128: a reader that returns (nil, 0, nil) has no complete package
			// in this message yet. Unlike TCP there is no buffered remainder to
			// grow, but the next message may still complete the package, so keep
			// reading instead of handing a nil package to the listener.
			if unmarshalPkg == nil {
				continue
			}

			s.addTask(unmarshalPkg)
		} else {
			s.addTask(pkg)
		}
	}

	return nil
}

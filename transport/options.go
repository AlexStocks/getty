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
	"time"
)

import (
	gxsync "github.com/dubbogo/gost/sync"
)

type ServerOption func(*ServerOptions)

type ServerOptions struct {
	addr string
	// tls
	sslEnabled          bool
	tlsConfigBuilder    TlsConfigBuilder
	tlsHandshakeTimeout time.Duration
	// maxConcurrentStartups bounds the accepted connections starting up at once.
	maxConcurrentStartups int
	// websocket
	path              string
	cert              string
	privateKey        string
	caCert            string
	readHeaderTimeout time.Duration
	idleTimeout       time.Duration
	handshakeTimeout  time.Duration
	// task queue
	tPool gxsync.GenericTaskPool
}

// WithLocalAddress @addr server listen address.
func WithLocalAddress(addr string) ServerOption {
	return func(o *ServerOptions) {
		o.addr = addr
	}
}

// WithServerTlsHandshakeTimeout sets the deadline for the TLS handshake of a
// connection accepted by a tcp server. Only positive values are used; the
// default is defaultTLSHandshakeTimeout (3 seconds).
func WithServerTlsHandshakeTimeout(timeout time.Duration) ServerOption {
	return func(o *ServerOptions) {
		if timeout > 0 {
			o.tlsHandshakeTimeout = timeout
		}
	}
}

// WithServerMaxConcurrentStartups sets how many accepted connections a tcp
// server may be starting up at once, counting the TLS handshake and the
// NewSessionCallback and OnOpen callbacks. Once that many are still starting,
// the accept loop stops accepting until one finishes, so later connections wait
// in the listener backlog instead of each holding a goroutine and a descriptor.
// Only positive values are used; the default is defaultMaxConcurrentStartups.
func WithServerMaxConcurrentStartups(n int) ServerOption {
	return func(o *ServerOptions) {
		if n > 0 {
			o.maxConcurrentStartups = n
		}
	}
}

// WithWebsocketServerPath @path: websocket request url path
func WithWebsocketServerPath(path string) ServerOption {
	return func(o *ServerOptions) {
		o.path = path
	}
}

// WithWebsocketServerReadHeaderTimeout 设置读取 HTTP 请求头的时限，默认 5 秒。仅接受正值。
func WithWebsocketServerReadHeaderTimeout(timeout time.Duration) ServerOption {
	return func(o *ServerOptions) {
		if timeout > 0 {
			o.readHeaderTimeout = timeout
		}
	}
}

// WithWebsocketServerIdleTimeout 设置 HTTP 长连接等待下一次请求的时限，默认 1 分钟。仅接受正值。
func WithWebsocketServerIdleTimeout(timeout time.Duration) ServerOption {
	return func(o *ServerOptions) {
		if timeout > 0 {
			o.idleTimeout = timeout
		}
	}
}

// WithWebsocketServerHandshakeTimeout 设置写入 WebSocket 升级响应的时限，默认 5 秒。仅接受正值。
func WithWebsocketServerHandshakeTimeout(timeout time.Duration) ServerOption {
	return func(o *ServerOptions) {
		if timeout > 0 {
			o.handshakeTimeout = timeout
		}
	}
}

// WithWebsocketServerCert @cert: server certificate file
func WithWebsocketServerCert(cert string) ServerOption {
	return func(o *ServerOptions) {
		o.cert = cert
	}
}

// WithWebsocketServerPrivateKey @key: server private key(contains its public key)
func WithWebsocketServerPrivateKey(key string) ServerOption {
	return func(o *ServerOptions) {
		o.privateKey = key
	}
}

// WithWebsocketServerRootCert @cert is the root certificate file to verify the legitimacy of server
func WithWebsocketServerRootCert(cert string) ServerOption {
	return func(o *ServerOptions) {
		o.caCert = cert
	}
}

// WithServerTaskPool sets the pool used to dispatch OnMessage and OnCron.
// Getty submits both through the pool's AddTaskAlways, so configuring a pool does
// not guarantee a strict concurrency limit: gost's NewTaskPoolSimple can start
// temporary goroutines when full. OnOpen/OnError/OnClose are invoked directly.
func WithServerTaskPool(pool gxsync.GenericTaskPool) ServerOption {
	return func(o *ServerOptions) {
		o.tPool = pool
	}
}

// WithServerSslEnabled enable use tls
func WithServerSslEnabled(sslEnabled bool) ServerOption {
	return func(o *ServerOptions) {
		o.sslEnabled = sslEnabled
	}
}

// WithServerTlsConfigBuilder sslConfig is tls config
func WithServerTlsConfigBuilder(tlsConfigBuilder TlsConfigBuilder) ServerOption {
	return func(o *ServerOptions) {
		o.tlsConfigBuilder = tlsConfigBuilder
	}
}

/////////////////////////////////////////
// Client Options
/////////////////////////////////////////

type ClientOption func(*ClientOptions)

type ClientOptions struct {
	addr                 string
	number               int
	reconnectInterval    int // reConnect Interval
	maxReconnectAttempts int // max reconnect attempts
	// tls
	sslEnabled       bool
	tlsConfigBuilder TlsConfigBuilder

	// the cert file of wss server which may contain server domain, server ip, the starting effective date, effective
	// duration, the hash alg, the len of the private key.
	// wss client will use it.
	cert string
	// task queue
	tPool gxsync.GenericTaskPool
}

// WithServerAddress @addr is server address.
func WithServerAddress(addr string) ClientOption {
	return func(o *ClientOptions) {
		o.addr = addr
	}
}

// WithReconnectInterval @reconnectInterval is server address.
func WithReconnectInterval(reconnectInterval int) ClientOption {
	return func(o *ClientOptions) {
		if 0 < reconnectInterval {
			o.reconnectInterval = reconnectInterval
		}
	}
}

// WithClientTaskPool sets the pool used to dispatch OnMessage and OnCron.
// Getty submits both through the pool's AddTaskAlways, so configuring a pool does
// not guarantee a strict concurrency limit: gost's NewTaskPoolSimple can start
// temporary goroutines when full. OnOpen/OnError/OnClose are invoked directly.
func WithClientTaskPool(pool gxsync.GenericTaskPool) ClientOption {
	return func(o *ClientOptions) {
		o.tPool = pool
	}
}

// WithConnectionNumber @num is connection number.
func WithConnectionNumber(num int) ClientOption {
	return func(o *ClientOptions) {
		if 0 < num {
			o.number = num
		}
	}
}

// WithRootCertificateFile @certs is client certificate file. it can be empty.
func WithRootCertificateFile(cert string) ClientOption {
	return func(o *ClientOptions) {
		o.cert = cert
	}
}

// WithClientSslEnabled enable use tls
func WithClientSslEnabled(sslEnabled bool) ClientOption {
	return func(o *ClientOptions) {
		o.sslEnabled = sslEnabled
	}
}

// WithClientTlsConfigBuilder sslConfig is tls config
func WithClientTlsConfigBuilder(tlsConfigBuilder TlsConfigBuilder) ClientOption {
	return func(o *ClientOptions) {
		o.tlsConfigBuilder = tlsConfigBuilder
	}
}

// WithReconnectAttempts @maxReconnectAttempts is max reconnect attempts.
func WithReconnectAttempts(maxReconnectAttempts int) ClientOption {
	return func(o *ClientOptions) {
		if 0 < maxReconnectAttempts {
			o.maxReconnectAttempts = maxReconnectAttempts
		}
	}
}

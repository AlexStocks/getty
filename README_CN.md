# getty

 *一个类似 Netty 的异步网络 I/O 库*

[![CI](https://github.com/AlexStocks/getty/actions/workflows/github-actions.yml/badge.svg?branch=master)](https://github.com/AlexStocks/getty/actions/workflows/github-actions.yml)
[![codecov](https://codecov.io/gh/AlexStocks/getty/branch/master/graph/badge.svg)](https://codecov.io/gh/AlexStocks/getty)
[![go.dev reference](https://img.shields.io/badge/go.dev-reference-007d9c?logo=go&logoColor=white&style=flat-square)](https://pkg.go.dev/github.com/AlexStocks/getty?tab=doc)
[![Go Report Card](https://goreportcard.com/badge/github.com/AlexStocks/getty)](https://goreportcard.com/report/github.com/AlexStocks/getty)
![license](https://img.shields.io/badge/license-Apache--2.0-green.svg)

## 简介

Getty 是一个使用 Golang 开发的异步网络 I/O 库。它适用于 TCP、UDP 和 WebSocket 网络协议，并提供了一致的接口 EventListener。

在 Getty 中，每个连接（会话）涉及两个独立的 Goroutine。一个负责读取 TCP 流、UDP 数据包或 WebSocket 数据包，而另一个负责处理逻辑并将响应写入网络写缓冲区。如果您的逻辑处理可能需要较长时间，建议您在 codec.go 的 (Codec)OnMessage 方法内自行启动一个新的逻辑处理 Goroutine。

此外，您可以在 codec.go 的 (Codec)OnCron 方法内管理心跳逻辑。如果您使用 TCP 或 UDP，应该自行发送心跳包，然后调用 session.go 的 (Session)UpdateActive 方法来更新会话的活动时间戳。您可以通过 codec.go 的 (Codec)OnCron 方法内使用 session.go 的 (Session)GetActive 方法来验证 TCP 会话是否已超时。

如果您使用 WebSocket，您无需担心心跳请求/响应，因为 Getty 在 session.go 的 (Session)handleLoop 方法内通过发送和接收 WebSocket ping/pong 帧来处理此任务。您只需在 codec.go 的 (Codec)OnCron 方法内使用 session.go 的 (Session)GetActive 方法检查 WebSocket 会话是否已超时。

有关代码示例，请参阅 [AlexStocks/getty-examples](https://github.com/AlexStocks/getty-examples)。

## 网络传输机制

在网络通信中，Getty 的数据传输接口并不保证数据一定会成功发送，它缺乏内部的重试机制。相反，Getty 将数据传输的结果委托给底层操作系统机制处理。在这种机制下，如果数据成功传输，将被视为成功；如果传输失败，则被视为失败。这些结果随后会传递给上层调用者。

上层调用者需要根据这些结果决定是否加入重试机制。这意味着当数据传输失败时，上层调用者必须根据情况采取不同的处理方式。例如，如果失败是由于连接断开导致的，上层调用者可以尝试基于 Getty 的自动重新连接结果重新发送数据。另外，如果失败是因为底层操作系统的发送缓冲区已满，发送者可以自行实现重试机制，在再次尝试传输之前等待发送缓冲区可用。

总之，Getty 的数据传输接口并不自带内部的重试机制；相反，是否在特定情况下实现重试逻辑由上层调用者决定。这种设计方法为开发者在控制数据传输行为方面提供了更大的灵活性。

## 框架架构图

Getty 框架采用分层架构设计，从上到下分为应用层、Getty 核心层和网络层：

```text
┌─────────────────────────────────────────────────────────────┐
│                    应用层 (Application Layer)                │
├─────────────────────────────────────────────────────────────┤
│  Application Code  │  Message Handler  │  Codec/ReadWriter  │
└─────────────────────────────────────────────────────────────┘
┌─────────────────────────────────────────────────────────────┐
│                   Getty 核心层 (Core Layer)                 │
├─────────────────────────────────────────────────────────────┤
│  Session Management │  Server Management │  Client Management │
│  Connection Mgmt    │  Event System     │  Options & Config  │
└─────────────────────────────────────────────────────────────┘
┌─────────────────────────────────────────────────────────────┐
│                    网络层 (Network Layer)                    │
├─────────────────────────────────────────────────────────────┤
│     TCP Protocol    │    UDP Protocol   │  WebSocket Protocol │
│     TLS/SSL         │                   │                   │
└─────────────────────────────────────────────────────────────┘
```

### 核心组件关系

1. **Session** 是核心组件，管理连接生命周期
2. **Server/Client** 提供不同协议的端点实现
3. **Connection** 封装底层网络连接
4. **EventListener** 处理各种事件
5. **Options** 提供灵活的配置方式

## 数据流处理

### 完整数据流图

```text
┌─────────────────────────────────────────────────────────────────────────────┐
│                            接收数据流                                        │
├─────────────────────────────────────────────────────────────────────────────┤
│  网络 → Getty → PkgHandler.Read() → EventListener.OnMessage() → 业务逻辑      │
└─────────────────────────────────────────────────────────────────────────────┘
┌─────────────────────────────────────────────────────────────────────────────┐
│                            发送数据流                                        │
├─────────────────────────────────────────────────────────────────────────────┤
│  业务逻辑 → WritePkg() → PkgHandler.Write() → Getty → 网络                   │
└─────────────────────────────────────────────────────────────────────────────┘
```

### 处理顺序
1. **PkgHandler 优先**：处理协议层解析/序列化
2. **EventListener 其次**：处理业务逻辑和事件
3. **两个独立 goroutine**：一个负责读取，一个负责处理

### 关键组件
- **PkgHandler**：实现 `ReadWriter` 接口，负责数据解析/序列化
- **EventListener**：实现 `EventListener` 接口，负责业务逻辑
- **OnMessage()**：`EventListener` 接口的方法，用于处理解析后的数据包

## 快速开始

### TCP 服务器示例

以下是一个简化的 TCP 服务器示例，展示 Getty 框架的核心用法：

```go
package main

import (
    "bytes"
    "fmt"
    "log"
    "time"
    getty "github.com/AlexStocks/getty/transport"
    gxsync "github.com/dubbogo/gost/sync"
)

// 数据包处理器 - 负责封包/解包
type EchoPackageHandler struct{}

// 解包：将网络字节流解析为应用层数据包
func (h *EchoPackageHandler) Read(session getty.Session, data []byte) (interface{}, int, error) {
    // 伪代码：实现长度前缀协议
    // 1. 检查是否有足够的数据读取长度头（4字节）
    if len(data) < 4 {
        return nil, 0, nil // 数据不足，等待更多数据
    }
    
    // 2. 解析数据包长度
    length := int(data[0])<<24 | int(data[1])<<16 | int(data[2])<<8 | int(data[3])
    
    // 3. 检查是否有完整的数据包
    if len(data) < 4+length {
        return nil, 0, nil // 数据包不完整，等待更多数据
    }
    
    // 4. 返回解析出的数据包和消费的字节数。
    // 复制负载。data 属于读缓冲区，下一帧会复用它；本示例又通过任务池异步分发
    // OnMessage，回调可能在复用之后才执行。
    return bytes.Clone(data[4 : 4+length]), 4 + length, nil
}

// 封包：将应用层数据包序列化为网络字节流
func (h *EchoPackageHandler) Write(session getty.Session, pkg interface{}) ([]byte, error) {
    // 伪代码：实现长度前缀协议
    // 1. 将应用数据转换为字节
    data := []byte(fmt.Sprintf("%v", pkg))
    
    // 2. 构建长度头（4字节）
    length := len(data)
    header := []byte{
        byte(length >> 24), byte(length >> 16), 
        byte(length >> 8), byte(length),
    }
    
    // 3. 返回完整的网络数据包
    return append(header, data...), nil
}

// 事件处理器 - 负责业务逻辑
type EchoMessageHandler struct{}

// 连接建立时调用
func (h *EchoMessageHandler) OnOpen(session getty.Session) error {
    log.Printf("新连接: %s", session.RemoteAddr())
    return nil
}

// 连接关闭时调用
func (h *EchoMessageHandler) OnClose(session getty.Session) {
    log.Printf("连接关闭: %s", session.RemoteAddr())
}

// 发生错误时调用
func (h *EchoMessageHandler) OnError(session getty.Session, err error) {
    log.Printf("连接错误: %s, 错误: %v", session.RemoteAddr(), err)
}

// 心跳检测 - 定期调用
func (h *EchoMessageHandler) OnCron(session getty.Session) {
    activeTime := session.GetActive()
    if time.Since(activeTime) > 30*time.Second {
        log.Printf("连接超时，关闭: %s", session.RemoteAddr())
        session.Close()
    }
}

// 收到消息时调用 - 核心业务逻辑
func (h *EchoMessageHandler) OnMessage(session getty.Session, pkg interface{}) {
    messageData, ok := pkg.([]byte)
    if !ok {
        log.Printf("invalid packet type: %T", pkg)
        return
    }
    log.Printf("收到消息: %s", string(messageData))
    
    // 业务逻辑：回显消息
    response := fmt.Sprintf("Echo: %s", string(messageData))
    if _, _, err := session.WritePkg(response, 5*time.Second); err != nil {
        log.Printf("发送失败: %v", err)
    }
}

// 新连接回调 - 配置会话
func newSession(session getty.Session) error {
    // 基础配置
    session.SetName("tcp-echo-session")
    session.SetMaxMsgLen(4096)
    session.SetReadTimeout(time.Second * 10)
    session.SetWriteTimeout(time.Second * 10)
    session.SetCronPeriod(5000) // 5秒心跳检测
    session.SetWaitTime(time.Second * 3)
    
    // 设置处理器
    session.SetPkgHandler(&EchoPackageHandler{})    // 数据包处理器
    session.SetEventListener(&EchoMessageHandler{}) // 事件处理器
    
    // 添加关闭回调
    session.AddCloseCallback("cleanup", "resources", func() {
        log.Printf("清理资源: %s", session.RemoteAddr())
    })
    
    return nil
}

func main() {
    // 创建任务池，用于执行 OnMessage 和 OnCron 回调。
    // 池大小不保证严格限制 OnMessage 和 OnCron 的并发数量。
    taskPool := gxsync.NewTaskPoolSimple(0)
    defer taskPool.Close()

    // 创建 TCP 服务器
    server := getty.NewTCPServer(
        getty.WithLocalAddress(":8080"),        // 监听地址
        getty.WithServerTaskPool(taskPool),    // 任务池
    )

    // 启动服务器
    log.Println("TCP 服务器启动在 :8080")
    server.RunEventLoop(newSession) // 开始事件循环
}
```

## 核心概念

### Session 会话管理

Session 是 Getty 框架的核心组件，负责管理客户端与服务器之间的连接会话。每个连接对应一个 Session 实例，提供完整的连接生命周期管理。

#### Session 接口

```go
type Session interface {
    Connection
    Reset()
    Conn() net.Conn
    Stat() string
    IsClosed() bool
    EndPoint() EndPoint
    SetMaxMsgLen(int)
    SetMaxWriteMsgLen(int)
    SetName(string)
    SetEventListener(EventListener)
    SetPkgHandler(ReadWriter)
    SetReader(Reader)
    SetWriter(Writer)
    GetActive() time.Time
    UpdateActive()
    SetCronPeriod(int)
    SetWaitTime(time.Duration)
    SetReadTimeout(time.Duration)
    SetWriteTimeout(time.Duration)
    GetAttribute(any) any
    SetAttribute(any, any)
    RemoveAttribute(any)
    WritePkg(pkg any, timeout time.Duration) (totalBytesLength int, sendBytesLength int, err error)
    WriteBytes([]byte) (int, error)
    WriteBytesArray(...[]byte) (int, error)
    Close()
    AddCloseCallback(handler, key any, callback CallBackFunc)
    RemoveCloseCallback(handler, key any)
}
```

#### 主要方法说明

##### 连接管理
- **`Conn()`**: 获取底层网络连接对象
- **`IsClosed()`**: 检查会话是否已关闭
- **`Close()`**: 关闭会话连接
- **`Reset()`**: 关闭会话，等待受管理工作和连接清理结束后重置状态。如果调用时本 Session 有任何受管理回调正在执行，则发起重置后立即返回，外部 goroutine 的调用也一样；否则同步等待。原有签名保持不变，但回调活跃期间的完成语义发生变化。
- **`TryReset()`**（可选 `TryResetter`）：如果调用时本 Session 有回调正在执行，返回 `ErrResetDuringCallback`，不发起重置；否则等待并返回本次重置结果。
- **`ResetAsync()`**（可选 `AsyncResetter`）：不阻塞地请求清理。每次调用返回独立的缓冲 channel，发送一次 error（成功为 `nil`）后关闭。并发未完成请求共享一次清理，但结果不会被后续重置覆盖。

`Session` 保持原有 `Reset()` 签名，可选接口无需现有自定义 Session 实现新增方法。在等待完成或复用会话前，应停止发起新操作。不能在被重置 Session 的回调内等待完成，应发起请求后返回：

```go
func (l *listener) OnClose(s getty.Session) {
    async, ok := s.(getty.AsyncResetter)
    if !ok {
        return
    }
    done := async.ResetAsync()
    go func() {
        if err := <-done; err != nil {
            return // Reset failed; do not recycle the session.
        }
        // 会话清理和重置成功完成，现在可以回收。
    }()
    // 返回，让重置任务能够结束对本回调的等待。
}
```

##### 配置设置
- **`SetName(string)`**: 设置会话名称
- **`SetMaxMsgLen(int)`**: 设置最大接收消息长度（默认 4 KiB），不限制发送的 WebSocket 消息
- **`SetMaxWriteMsgLen(int)`**: 设置单条发送 WebSocket 消息的最大载荷长度（0 表示不限制），与接收上限独立配置
- **`SetCronPeriod(int)`**: 设置心跳检测周期（毫秒）
- **`SetWaitTime(time.Duration)`**: 设置连接关闭时的 linger 时间和 TCP 任务排空上限（默认 3 秒）。正常收到 EOF 后，已入队的请求可在 OnClose 前回包。超时、Close 或 Reset 会打断等待，OnClose 此时可能与正在执行的回调重叠。详见[生命周期契约](doc/lifecycle.md)。
- **`SetReadTimeout(time.Duration)`**: 设置读取超时时间
- **`SetWriteTimeout(time.Duration)`**: 设置写入超时时间

##### 处理器设置
- **`SetEventListener(EventListener)`**: 设置事件监听器，处理连接生命周期事件
- **`SetPkgHandler(ReadWriter)`**: 设置数据包处理器，负责解析和序列化网络数据
- **`SetReader(Reader)`**: 设置数据读取器，用于自定义数据解析
- **`SetWriter(Writer)`**: 设置数据写入器，用于自定义数据序列化

##### 数据发送
- **`WritePkg(pkg any, timeout time.Duration)`**: 发送数据包，返回总字节数和成功发送字节数
- **`WriteBytes([]byte)`**: 发送字节数据
- **`WriteBytesArray(...[]byte)`**: 发送多个字节数组

##### 属性管理
- **`GetAttribute(key any)`**: 获取会话属性
- **`SetAttribute(key any, value any)`**: 设置会话属性
- **`RemoveAttribute(key any)`**: 删除会话属性

##### 统计信息
- **`Stat()`**: 获取会话统计信息（连接状态、读写字节数、包数量等）

#### 活跃时间更新机制

##### 自动活跃时间更新
```go
// Getty 在以下情况下自动更新会话活跃时间：
// 1. 从网络接收数据时
func (t *gettyTCPConn) recv(p []byte) (int, error) {
    // ... 接收数据逻辑
    t.UpdateActive() // 自动调用 - 更新 GetActive() 值
    return length, err
}

// 2. WebSocket ping/pong 帧（仅 WebSocket）
func (w *gettyWSConn) handlePing(message string) error {
    w.UpdateActive() // 收到 ping 时更新
    return w.writePong([]byte(message))
}

func (w *gettyWSConn) handlePong(string) error {
    w.UpdateActive() // 收到 pong 时更新
    return nil
}

// 注意：TCP/UDP send 不会自动调用 UpdateActive()
// 只有"数据接收"和 WebSocket ping/pong 会更新活跃时间
```

##### 服务端心跳检测
```go
// 服务端定期为每个会话自动调用 OnCron
func (h *ServerMessageHandler) OnCron(session getty.Session) {
    // 获取最后活跃时间（在数据接收或 WS ping/pong 时自动更新）
    activeTime := session.GetActive()
    idleTime := time.Since(activeTime)
    
    log.Printf("心跳检测: %s, 最后活跃: %v, 空闲: %v", 
        session.RemoteAddr(), activeTime, idleTime)
    
    // 检查是否超时
    if idleTime > 30*time.Second {
        log.Printf("客户端超时，关闭连接: %s", session.RemoteAddr())
        session.Close()
    }
}
```

##### 活跃时间更新时间线
```go
// 示例时间线，显示 GetActive() 值何时变化：
// 00:00:00 - 连接建立，GetActive() = 2024-01-01 10:00:00
// 00:00:05 - 服务端接收客户端数据，GetActive() = 2024-01-01 10:00:05  
// 00:00:10 - 服务端接收客户端数据，GetActive() = 2024-01-01 10:00:10
// 00:00:15 - OnCron 被调用，检查空闲时间：5 秒
// 00:00:20 - OnCron 被调用，检查空闲时间：10 秒
// 00:00:30 - OnCron 被调用，检测到超时，关闭连接
```

##### 关键要点
- **自动更新**：活跃时间仅在数据接收或 WebSocket ping/pong 时更新
- **服务端检测**：服务端定期调用 OnCron 检查客户端活动
- **无需客户端请求**：心跳检测是服务端发起的，不需要客户端请求
- **实时监控**：GetActive() 反映真实的网络活动

### Server 服务器管理

Getty 提供了多种类型的服务器实现，支持 TCP、UDP、WebSocket 和 WSS 协议。

#### TCP 服务器

```go
// 创建 TCP 服务器
server := getty.NewTCPServer(
    getty.WithLocalAddress(":8080"),       // 监听地址
    getty.WithServerTaskPool(taskPool),    // 任务池
)
```

#### 服务器接口

```go
type Server interface {
    EndPoint
}

type StreamServer interface {
    Server
    Listener() net.Listener
}

type PacketServer interface {
    Server
    PacketConn() net.PacketConn
}
```

#### 主要方法

- **`RunEventLoop(newSession NewSessionCallback)`**: 启动事件循环，处理客户端连接
- **`Close()`**: 关闭服务器
- **`IsClosed()`**: 检查服务器是否已关闭
- **`ID()`**: 获取服务器ID
- **`EndPointType()`**: 获取端点类型

#### 服务端关闭

`Server.Close()` 停止接受连接，通常会等待已登记的事件循环退出。TCP/UDP
的 `NewSessionCallback`、`OnOpen` 初始化回调活跃期间，或已接受的 TCP 连接仍在
完成 TLS 握手时，它发起关闭但不等待
这些循环退出，因此可以在这两个回调中直接调用，不会等待当前回调所在的
goroutine 结束（同步执行的 TLS 配置钩子，如 `GetConfigForClient`、
`GetCertificate`，同样可以直接调用 `Close()`）。

这个例外作用于整个服务端：初始化回调或 TLS 握手活跃期间，外部 goroutine 调用
`Close()`
也可能在事件循环退出前返回。这不是对调用者 goroutine 身份的识别。
应先让回调返回；如果需要等待循环退出，在回调结束后从外部再次调用
`Close()`。不要在回调内等待第二次调用完成。初始化回调返回错误或发生 panic
后，也会撤销初始化活动登记，不会一直保持提前返回模式。

每个被接受的 TCP 连接都在自己的 goroutine 中完成 TLS 握手和初始化，而不是在
accept goroutine 上。已建立 TCP 连接但不发 ClientHello 的 TLS 客户端会在
`WithServerTlsHandshakeTimeout`（默认 3 秒）到期时被断开，不会阻塞新连接；
缓慢的 `OnOpen` 也不会阻止其他客户端被接受。`Server.Close()` 会取消仍在进行
的握手并立即返回，不等待它结束。握手仍处于活动期时再次调用 `Close()` 同样
不会等待；公共 API 不提供启动结束的通知，只有在启动结束之后调用 `Close()`
才会等待清理。因此不同连接的
`NewSessionCallback` 和 `OnOpen` 可能并发执行，共享状态需要自行同步。同一时刻最多
只有 `WithServerMaxConcurrentStartups`（默认 1024）个连接处于启动中；当这么多连接
都还在握手或回调里时，accept 循环会暂停接受新连接直到其中一个完成，后续连接会留在
listener backlog 中等待，而不是各自占用一个 goroutine 和一个文件描述符。

对于 WS/WSS，`Server.Close()` 给 HTTP 请求一秒钟完成处理，随后强制关闭剩余的
HTTP 连接。服务器另有一秒钟向已升级的 WebSocket 连接尽力发送 Close 帧，之后直接
关闭传输层，以免等待写入 TLS close_notify。会话回调可以异步完成。若关闭发生在
`NewSessionCallback` 期间，回调返回后会清理会话。并发调用 `Close()` 时，
后续调用可能会在首次调用完成关闭前返回。

#### 事件循环

服务器通过 `RunEventLoop` 方法启动事件循环：

```go
func (s *server) RunEventLoop(newSession NewSessionCallback) {
    if s.IsClosed() {
        return
    }

    var wssConfig *tls.Config
    if s.endPointType == WSS_SERVER {
        wssConfig = s.buildWSSTLSConfig()
    }

    if err := s.listen(); err != nil {
        if perrors.Cause(err) == errServerClosed {
            return
        }
        panic(fmt.Errorf("server.listen() = error:%+v", perrors.WithStack(err)))
    }

    switch s.endPointType {
    case TCP_SERVER:
        s.runTCPEventLoop(newSession)
    case UDP_ENDPOINT:
        s.runUDPEventLoop(newSession)
    case WS_SERVER, WSS_SERVER:
        s.runWSEventLoop(newSession, wssConfig)
    default:
        panic(fmt.Sprintf("illegal server type %s", s.endPointType.String()))
    }
}
```

### Options 配置系统

Getty 使用函数式选项模式来配置服务器和客户端，提供了灵活的配置方式。

#### Server Options 服务器选项

**基础配置**
- **`WithLocalAddress(addr string)`**: 设置服务器监听地址
- **`WithServerTaskPool(pool GenericTaskPool)`**: 设置服务器任务池；池大小不保证严格限制 `OnMessage` 和 `OnCron` 的并发数量

**WebSocket 配置**
- **`WithWebsocketServerPath(path string)`**: 设置 WebSocket 请求路径
- `WithWebsocketServerReadHeaderTimeout(d)` 限制读取 HTTP 请求头和完成 WSS TLS 握手的时间，默认 5 秒。
- `WithWebsocketServerIdleTimeout(d)` 限制 HTTP 长连接等待下一次请求的时间，默认 1 分钟。
- `WithWebsocketServerHandshakeTimeout(d)` 限制写入 WebSocket 升级响应的时间，默认 5 秒。
- **`WithWebsocketServerCert(cert string)`**: 设置服务器证书文件
- **`WithWebsocketServerPrivateKey(key string)`**: 设置服务器私钥文件
- **`WithWebsocketServerRootCert(cert string)`**: 设置根证书文件

超时选项接受正数 `time.Duration`。升级成功后，WebSocket 会话使用自身的读写超时。

**TLS 配置**
- **`WithServerSslEnabled(sslEnabled bool)`**: 启用/禁用 SSL
- **`WithServerTlsConfigBuilder(builder TlsConfigBuilder)`**: 设置 TLS 配置构建器
- **`WithServerTlsHandshakeTimeout(timeout time.Duration)`**: 设置被接受的 TCP 连接完成 TLS 握手的时限，默认 3 秒，仅接受正值。握手在 `NewSessionCallback` 和 `OnOpen` 之前完成。
- **`WithServerMaxConcurrentStartups(n int)`**: 设置 TCP 服务器同一时刻处于启动中（TLS 握手以及 `NewSessionCallback`、`OnOpen` 回调）的连接数上限，默认 1024。达到上限后 accept 循环暂停接受新连接，直到有连接完成启动。仅接受正值。

#### Client Options 客户端选项

**基础配置**
- **`WithServerAddress(addr string)`**: 设置服务器地址
- **`WithConnectionNumber(num int)`**: 设置连接数量
- **`WithClientTaskPool(pool GenericTaskPool)`**: 设置客户端任务池；池大小不保证严格限制 `OnMessage` 和 `OnCron` 的并发数量

**重连配置**
- **`WithReconnectInterval(interval int)`**: 设置重连间隔（纳秒）
- **`WithReconnectAttempts(maxAttempts int)`**: 设置最大重连次数

**证书配置**
- **`WithRootCertificateFile(cert string)`**: 设置根证书文件
- **`WithClientSslEnabled(sslEnabled bool)`**: 启用/禁用客户端 SSL
- **`WithClientTlsConfigBuilder(builder TlsConfigBuilder)`**: 设置客户端 TLS 配置

#### 任务池与消息并发

Getty 通过所配置任务池的 `AddTaskAlways()` 提交 `OnMessage` 和 `OnCron` 回调；
`OnOpen`、`OnError` 和 `OnClose` 直接调用，不经过任务池。
当前依赖 gost v1.15.1 的 `NewTaskPoolSimple` 在池满时会启动临时 goroutine，
因此池大小不构成严格的 `OnMessage` 和 `OnCron` 并发上限或在途消息总量上限，即使设置为 1
也一样。

当回调等待数据库或 RPC 时，持续输入可能增加 goroutine、保留的消息和下游请求。
仅配置任务池不能保证消息处理总量有界，也不保证提供网络背压（让消息读取随处理能力
放慢）。如需有界的过载策略，应单独设计：满载时等待、拒绝任务还是关闭会话，以及
关闭时如何取消等待。将 `AddTaskAlways()` 改成阻塞式 `AddTask()` 会影响读取时序
和关闭行为，需要先明确这些策略。

#### 配置示例

**TCP 服务器配置**
```go
// 创建任务池；池大小不保证严格限制 OnMessage 和 OnCron 的并发数量。
taskPool := gxsync.NewTaskPoolSimple(0)
defer taskPool.Close()

// TCP 服务器配置
server := getty.NewTCPServer(
    getty.WithLocalAddress(":8080"),       // 监听地址
    getty.WithServerTaskPool(taskPool),    // 任务池
)

// 启动服务器
server.RunEventLoop(newSession)
```

## 高级特性

### 回调系统

Getty 提供了一个强大的回调系统，允许您为会话生命周期事件注册和管理回调函数。这对于清理操作、资源管理和自定义事件处理特别有用。

#### 主要特性

- **线程安全操作**：所有回调操作都受到互斥锁保护
- **替换语义**：使用相同的 (handler, key) 添加会替换现有回调并保持位置不变
- **Panic 安全性**：在会话关闭期间，回调在专用 goroutine 中运行，带有 defer/recover；panic 会被记录堆栈跟踪且不会逃逸出关闭路径
- **有序执行**：回调按照添加的顺序执行

#### 使用示例

```go
// 添加关闭回调
session.AddCloseCallback("cleanup", "resources", func() {
    // 当会话关闭时清理资源
    cleanupResources()
})

// 移除特定回调
// 即使从未添加过该对也可以安全调用（无操作）
session.RemoveCloseCallback("cleanup", "resources")

// 当会话关闭时，回调会自动执行
```

**注意**：在会话关闭期间，回调在专用 goroutine 中顺序执行以保持添加顺序，带有 defer/recover 来记录 panic 而不让它们逃逸出关闭路径。

#### 回调管理

- **AddCloseCallback**：注册一个在会话关闭时执行的回调
- **RemoveCloseCallback**：移除之前注册的回调（未找到时无操作；可安全多次调用）
- **线程安全**：所有操作都是线程安全的，可以并发调用

#### 类型要求

`handler` 和 `key` 参数必须是**可比较的类型**，支持 `==` 操作符：

**✅ 支持的类型：**
- **基本类型**：`string`、`int`、`int8`、`int16`、`int32`、`int64`、`uint`、`uint8`、`uint16`、`uint32`、`uint64`、`uintptr`、`float32`、`float64`、`bool`、`complex64`、`complex128`
  - ⚠️ 避免使用 `float*`/`complex*` 作为键，因为 NaN 和精度语义问题；建议使用字符串/整数
- **指针类型**：指向任何类型的指针（如 `*int`、`*string`、`*MyStruct`）
- **接口类型**：仅当其动态值为可比较类型时可比较；若动态值不可比较，使用"=="将被安全忽略并记录错误日志
- **通道类型**：通道类型（按通道标识比较）
- **数组类型**：可比较元素的数组（如 `[3]int`、`[2]string`）
- **结构体类型**：所有字段都是可比较类型的结构体

**⚠️ 不可比较类型（将被安全忽略并记录错误日志）：**
- `map` 类型（如 `map[string]int`）
- `slice` 类型（如 `[]int`、`[]string`）
- `func` 类型（如 `func()`、`func(int) string`）
- 包含不可比较字段的结构体（maps、slices、functions）

**示例：**
```go
// ✅ 有效用法
session.AddCloseCallback("user", "cleanup", callback)
session.AddCloseCallback(123, "cleanup", callback)
session.AddCloseCallback(true, false, callback)

// ⚠️ 不可比较类型（安全忽略并记录错误日志）
session.AddCloseCallback(map[string]int{"a": 1}, "key", callback)  // 记录日志并忽略
session.AddCloseCallback([]int{1, 2, 3}, "key", callback)          // 记录日志并忽略
```

## 许可证

Apache 许可证 2.0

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
	"sync"
	"sync/atomic"
)

import (
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// Logger for user who want to customize logger of getty
type Logger interface {
	Info(args ...any)
	Warn(args ...any)
	Error(args ...any)
	Debug(args ...any)
	Infof(fmt string, args ...any)
	Warnf(fmt string, args ...any)
	Errorf(fmt string, args ...any)
	Debugf(fmt string, args ...any)
}

type LoggerLevel int8

const (
	// LoggerLevelDebug DebugLevel logs are typically voluminous, and are usually disabled in
	// production.
	LoggerLevelDebug = LoggerLevel(zapcore.DebugLevel)
	// LoggerLevelInfo InfoLevel is the default logging priority.
	LoggerLevelInfo = LoggerLevel(zapcore.InfoLevel)
	// LoggerLevelWarn WarnLevel logs are more important than Infof, but don't need individual
	// human review.
	LoggerLevelWarn = LoggerLevel(zapcore.WarnLevel)
	// LoggerLevelError ErrorLevel logs are high-priority. If an application is running smoothly,
	// it shouldn't generate any error-level logs.
	LoggerLevelError = LoggerLevel(zapcore.ErrorLevel)
	// LoggerLevelDPanic DPanicLevel logs are particularly important errors. In development the
	// logger panics after writing the message.
	LoggerLevelDPanic = LoggerLevel(zapcore.DPanicLevel)
	// LoggerLevelPanic PanicLevel logs a message, then panics.
	LoggerLevelPanic = LoggerLevel(zapcore.PanicLevel)
	// LoggerLevelFatal FatalLevel logs a message, then calls os.Exit(1).
	LoggerLevelFatal = LoggerLevel(zapcore.FatalLevel)
)

var (
	// log is the logger the helpers below write through. It is replaced by
	// SetLogger/SetLoggerLevel/SetLoggerCallerDisable while other goroutines are
	// logging - a session that dies during a live SetLogger used to read a half
	// written interface value - so the swap goes through an atomic pointer
	// instead of a plain variable.
	log atomic.Pointer[Logger]

	loggerConfigMu         sync.Mutex // configuration writers only; never on the logging path
	zapLoggerConfig        = zap.NewDevelopmentConfig()
	zapLoggerEncoderConfig = zapcore.EncoderConfig{
		TimeKey:        "time",
		LevelKey:       "level",
		NameKey:        "logger",
		CallerKey:      "caller",
		MessageKey:     "message",
		StacktraceKey:  "stacktrace",
		EncodeLevel:    zapcore.CapitalColorLevelEncoder,
		EncodeTime:     zapcore.ISO8601TimeEncoder,
		EncodeDuration: zapcore.SecondsDurationEncoder,
		EncodeCaller:   zapcore.ShortCallerEncoder,
	}
)

func init() {
	zapLoggerConfig.EncoderConfig = zapLoggerEncoderConfig
	zapLogger, _ := zapLoggerConfig.Build()
	storeLogger(zapLogger.Sugar())

	// todo: flushes buffer when redirect log to file.
	// var exitSignal = make(chan os.Signal)
	// signal.Notify(exitSignal, syscall.SIGTERM, syscall.SIGINT)
	// go func() {
	// 	<-exitSignal
	// 	// Sync calls the underlying Core's Sync method, flushing any buffered log
	// 	// entries. Applications should take care to call Sync before exiting.
	// 	err := zapLogger.Sync() // flushes buffer, if any
	// 	if err != nil {
	// 		fmt.Printf("zapLogger sync err: %+v", perrors.WithStack(err))
	// 	}
	// 	os.Exit(0)
	// }()
}

// currentLogger returns the logger the helpers below write through.
func currentLogger() Logger {
	return *log.Load()
}

// storeLogger installs the package level logger. Holding the interface value
// behind a pointer is what makes the swap safe: the value the helpers read is
// never written in place, it is replaced by one atomic store.
func storeLogger(logger Logger) {
	log.Store(&logger)
}

// SetLogger customize yourself logger.
func SetLogger(logger Logger) {
	log.Store(&logger)
}

// GetLogger get getty logger
func GetLogger() Logger {
	return currentLogger()
}

// SetLoggerLevel set logger level.
//
// It rebuilds and installs the built-in sugared logger, so a logger previously
// installed with SetLogger is replaced - the level of a custom logger cannot be
// set through here.
func SetLoggerLevel(level LoggerLevel) error {
	for {
		cfg := loggerConfigSnapshot()
		logger, err := cfg.Build()
		if err != nil {
			return err
		}

		loggerConfigMu.Lock()
		// Caller information can only be disabled. If that happened during
		// Build, retry once rather than publishing the old caller policy.
		if cfg.DisableCaller != zapLoggerConfig.DisableCaller {
			loggerConfigMu.Unlock()
			continue
		}
		// All snapshots share the same AtomicLevel. Never replace that field
		// while IsDebugEnabled and GetLoggerLevel read it without a lock.
		zapLoggerConfig.Level.SetLevel(zapcore.Level(level))
		storeLogger(logger.Sugar())
		loggerConfigMu.Unlock()
		return nil
	}
}

// Build can open sinks. Copy the config under the lock, then build outside it.
func loggerConfigSnapshot() zap.Config {
	loggerConfigMu.Lock()
	defer loggerConfigMu.Unlock()
	return zapLoggerConfig
}

// debugEnabler is the optional interface a Logger implements to report whether it
// writes debug records. getty cannot see inside a logger installed with SetLogger,
// so one that implements this is believed, and one that does not keeps the
// historical behaviour of being judged by the built-in level.
type debugEnabler interface {
	DebugEnabled() bool
}

// IsDebugEnabled reports whether debug records are currently written.
//
// A caller on a hot path uses it to skip building log arguments: variadic
// ...any arguments are boxed at the call site, so a Debugf that the level
// discards still costs an allocation per call. gettyTCPConn.Send logs every
// write, which made that a per-packet cost.
//
// A logger installed with SetLogger that implements DebugEnabled reports for
// itself; that is the only way a custom logger can keep the guarded hot paths from
// dropping records it would write. Without it this falls back to the level
// configured through SetLoggerLevel, which describes the built-in logger only -
// note that SetLoggerLevel installs that built-in logger, replacing a custom one.
func IsDebugEnabled() bool {
	if logger, ok := currentLogger().(debugEnabler); ok {
		return logger.DebugEnabled()
	}

	return zapLoggerConfig.Level.Enabled(zapcore.DebugLevel)
}

// GetLoggerLevel returns the level configured through SetLoggerLevel, so a
// caller can restore it exactly. Like IsDebugEnabled it describes the built-in
// logger; a logger installed with SetLogger does not report its own level here.
func GetLoggerLevel() LoggerLevel {
	return LoggerLevel(zapLoggerConfig.Level.Level())
}

// SetLoggerCallerDisable disable caller info in production env for performance improve.
// It is highly recommended that you execute this method in a production environment.
func SetLoggerCallerDisable() error {
	cfg := loggerConfigSnapshot()
	cfg.Development = false
	cfg.DisableCaller = true
	logger, err := cfg.Build()
	if err != nil {
		return err
	}

	loggerConfigMu.Lock()
	zapLoggerConfig.Development = false
	zapLoggerConfig.DisableCaller = true
	storeLogger(logger.Sugar())
	loggerConfigMu.Unlock()
	return nil
}

// Debug
func Debug(args ...any) {
	currentLogger().Debug(args...)
}

// Debugf
func Debugf(template string, args ...any) {
	currentLogger().Debugf(template, args...)
}

// Info
func Info(args ...any) {
	currentLogger().Info(args...)
}

// Infof
func Infof(template string, args ...any) {
	currentLogger().Infof(template, args...)
}

// Warn
func Warn(args ...any) {
	currentLogger().Warn(args...)
}

// Warnf
func Warnf(template string, args ...any) {
	currentLogger().Warnf(template, args...)
}

// Error
func Error(args ...any) {
	currentLogger().Error(args...)
}

// Errorf
func Errorf(template string, args ...any) {
	currentLogger().Errorf(template, args...)
}

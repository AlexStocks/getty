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
	"net/http"
	"net/http/httptest"
	"testing"
)

import (
	"github.com/stretchr/testify/assert"
)

import (
	logutil "github.com/AlexStocks/getty/util"
)

// TestHTTPServerErrorLogUsesGettyLogger is the regression test for #77: errors
// the http.Server behind a ws/wss server reports through its ErrorLog went to
// the standard logger and ignored logutil.SetLogger.
func TestHTTPServerErrorLogUsesGettyLogger(t *testing.T) {
	capture := &logLineRecorder{}
	prev := logutil.GetLogger()
	logutil.SetLogger(capture)
	defer logutil.SetLogger(prev)

	srv := newHTTPServer("127.0.0.1:0", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom from handler")
	}))
	ts := httptest.NewUnstartedServer(srv.Handler)
	ts.Config.ErrorLog = srv.ErrorLog
	ts.Start()
	defer ts.Close()

	_, _ = http.Get(ts.URL)

	assert.True(t, capture.contains("boom from handler"),
		"http.Server errors must reach the getty logger, got %v", capture.snapshot())
}

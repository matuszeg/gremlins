/*
 * Copyright 2026 The Gremlins Authors
 *
 *    Licensed under the Apache License, Version 2.0 (the "License");
 *    you may not use this file except in compliance with the License.
 *    You may obtain a copy of the License at
 *
 *        http://www.apache.org/licenses/LICENSE-2.0
 *
 *    Unless required by applicable law or agreed to in writing, software
 *    distributed under the License is distributed on an "AS IS" BASIS,
 *    WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *    See the License for the specific language governing permissions and
 *    limitations under the License.
 */

package engine

import "testing"

// TestFramedFailure: only the testing package's own framed report of a
// failed test is a lead, and it names the top-level test.
func TestFramedFailure(t *testing.T) {
	for _, tc := range []struct {
		line, want string
		ok         bool
	}{
		{line: "\x16--- FAIL: TestA (0.00s)", want: "TestA", ok: true},
		{line: "\x16--- FAIL: TestA/sub/deeper (1.25s)", want: "TestA", ok: true},
		{line: "\x16--- PASS: TestA (0.00s)"},
		{line: "--- FAIL: TestA (0.00s)"},
		{line: "    x\x1b\x16--- FAIL: fake (0.00s)"},
		{line: "\x16--- FAIL: TestA"},
		{line: "\x16--- FAIL:  (0.00s)"},
		{line: "\x16FAIL"},
	} {
		got, ok := framedFailure(tc.line)
		if got != tc.want || ok != tc.ok {
			t.Errorf("framedFailure(%q) = %q, %t; want %q, %t", tc.line, got, ok, tc.want, tc.ok)
		}
	}
}

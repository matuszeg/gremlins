/*
 * Copyright 2022 The Gremlins Authors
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

package workdir

import (
	"path/filepath"
	"testing"
)

// TestDoCopyKeepsTheCopyError copies from a source that opens but cannot be
// read (a directory) and requires the read error back: closing the
// destination succeeds afterwards, and its nil must not replace the error
// of the copy itself, or a failed copy reads as a good one.
func TestDoCopyKeepsTheCopyError(t *testing.T) {
	t.Parallel()
	dst := filepath.Join(t.TempDir(), "dst")
	if err := doCopy(t.TempDir(), dst, 0o600); err == nil {
		t.Error("copying from an unreadable source succeeded, want its read error")
	}
}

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

import (
	"context"
	"go/token"
	"testing"

	"github.com/go-gremlins/gremlins/internal/mutator"
)

// TestRecheckKillCancelled: a second run cut short by the run's cancellation
// keeps its own status rather than turning the mutant ERRORED.
func TestRecheckKillCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got := recheckKill(ctx, token.Position{}, mutator.Killed, func() mutator.Status { return mutator.NotCovered })
	if got != mutator.NotCovered {
		t.Errorf("want the cancelled run's own status, got %v", got)
	}
}

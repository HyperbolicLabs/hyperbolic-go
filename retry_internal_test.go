/*
Copyright 2026 Hyperbolic Labs, Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package hyperbolic

import (
	"math"
	"testing"
	"time"
)

func TestBackoffDoesNotOverflowDuration(t *testing.T) {
	p := RetryPolicy{MaxAttempts: 5, BaseDelay: time.Duration(math.MaxInt64/2 + 1), MaxDelay: 0}
	d := p.backoff(3)
	if d <= 0 {
		t.Fatalf("backoff(3) = %v, want positive duration without overflow", d)
	}
}

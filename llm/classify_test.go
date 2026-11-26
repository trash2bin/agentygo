package llm

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"time"
)

func TestClassifyOutcomes(t *testing.T) {
	now := time.Date(2026, 3, 4, 22, 0, 0, 0, time.UTC)
	rules := []patternRule{
		{source: "429|rate limit", re: mustCompile(t, "429|rate limit"), wait: 2 * time.Minute},
		{source: "401|unauthorized", re: mustCompile(t, "401|unauthorized"), untilTomorrow: true},
	}
	tests := map[string]struct {
		out        attemptOutcome
		rules      []patternRule
		want       attemptClass
		wantWait   time.Duration
		wantAction attemptAction
	}{
		"success": {
			out:        attemptOutcome{},
			rules:      rules,
			want:       classOK,
			wantAction: actionSuccess,
		},
		"cooldown skip": {
			out:        attemptOutcome{callErr: errSkipProvider},
			rules:      rules,
			want:       classSkipCooldown,
			wantAction: actionSkip,
		},
		"busy skip": {
			out:        attemptOutcome{callErr: errSkipBusy},
			rules:      rules,
			want:       classSkipBusy,
			wantAction: actionSkip,
		},
		"rate limit skip": {
			out:        attemptOutcome{callErr: errSkipRateLimit},
			rules:      rules,
			want:       classSkipRateLimit,
			wantAction: actionSkip,
		},
		"caller canceled": {
			out:        attemptOutcome{callErr: context.Canceled, canceledErr: context.Canceled},
			rules:      rules,
			want:       classCanceled,
			wantAction: actionTerminal,
		},
		"configured limit pattern": {
			out:        attemptOutcome{callErr: errors.New("429 rate limit reached")},
			rules:      rules,
			want:       classPatterned,
			wantWait:   2 * time.Minute,
			wantAction: actionNextTarget,
		},
		"configured pattern until tomorrow": {
			out:        attemptOutcome{callErr: errors.New("401 Unauthorized")},
			rules:      rules,
			want:       classPatterned,
			wantWait:   2 * time.Hour,
			wantAction: actionNextTarget,
		},
		"unconfigured failure": {
			out:        attemptOutcome{callErr: errors.New("connection reset")},
			rules:      rules,
			want:       classFailed,
			wantAction: actionRetry,
		},
		"provider without patterns": {
			out:        attemptOutcome{callErr: errors.New("429 rate limit reached")},
			want:       classFailed,
			wantAction: actionRetry,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got := classify(test.out, test.rules, now)
			if got.class != test.want {
				t.Fatalf("class = %d, want %d", got.class, test.want)
			}
			if got.wait != test.wantWait {
				t.Fatalf("wait = %v, want %v", got.wait, test.wantWait)
			}
			if action := policyFor(got.class).action; action != test.wantAction {
				t.Fatalf("action = %d, want %d", action, test.wantAction)
			}
		})
	}
}

func mustCompile(t *testing.T, pattern string) *regexp.Regexp {
	t.Helper()
	return regexp.MustCompile("(?i)" + pattern)
}

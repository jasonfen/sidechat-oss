package main

import (
	"fmt"
	"net/http"
	"sync"
	"time"
)

// --- Auth rate limiting ---
// Per-IP counter of failed auth attempts, shared by /auth/challenge,
// /auth/token and both login forms. Blocks brute force of weak passwords and
// nonce flooding. Counts only failures, so a correct login doesn't burn the
// budget.

const (
	authRateWindow = 60 * time.Second
	authRateMax    = 10
)

type rateRec struct {
	count   int
	resetAt time.Time
}

var (
	authRateMu    sync.Mutex
	authRateLimit = map[string]*rateRec{}
)

// checkAuthRateLimit writes the 429 and returns true when this IP is over
// the limit.
func checkAuthRateLimit(w http.ResponseWriter, r *http.Request) bool {
	limited, retryAfter := authRateLimited(getClientIP(r))
	if !limited {
		return false
	}
	w.Header().Set("Retry-After", fmt.Sprint(retryAfter))
	errJSON(w, 429, "Too many auth attempts — try again later")
	return true
}

// authRateLimited reports whether ip is over the limit, and the seconds left.
func authRateLimited(ip string) (limited bool, retryAfter int64) {
	now := time.Now()
	authRateMu.Lock()
	rec := authRateLimit[ip]
	limited = rec != nil && rec.resetAt.After(now) && rec.count >= authRateMax
	if limited {
		ms := rec.resetAt.Sub(now).Milliseconds()
		retryAfter = max(1, (ms+999)/1000)
	}
	authRateMu.Unlock()
	return limited, retryAfter
}

func recordAuthFailure(r *http.Request) { recordAuthFailureIP(getClientIP(r)) }

func recordAuthFailureIP(ip string) {
	now := time.Now()
	authRateMu.Lock()
	defer authRateMu.Unlock()
	if rec := authRateLimit[ip]; rec == nil || rec.resetAt.Before(now) {
		authRateLimit[ip] = &rateRec{count: 1, resetAt: now.Add(authRateWindow)}
	} else {
		rec.count++
	}
}

// sweepAuthRateLimit runs every 5 minutes so the map can't grow forever from
// one-off attackers.
func sweepAuthRateLimit() {
	now := time.Now()
	authRateMu.Lock()
	defer authRateMu.Unlock()
	for ip, rec := range authRateLimit {
		if rec.resetAt.Before(now) {
			delete(authRateLimit, ip)
		}
	}
}

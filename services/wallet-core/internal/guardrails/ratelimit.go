package guardrails

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// RateLimitMiddleware enforces a per-IP per-minute ceiling on mutating HTTP requests.
func RateLimitMiddleware(rdb *redis.Client, maxPerMinute int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
				next.ServeHTTP(w, r)
				return
			}

			ip, _, err := net.SplitHostPort(r.RemoteAddr)
			if err != nil || ip == "" {
				ip = r.RemoteAddr
			}

			bucket := time.Now().UTC().Unix() / 60
			key := fmt.Sprintf("korapay:ratelimit:%s:%d", ip, bucket)

			count, err := rdb.Incr(r.Context(), key).Result()
			if err == nil {
				if count == 1 {
					_ = rdb.Expire(r.Context(), key, 90*time.Second).Err()
				}
				w.Header().Set("X-RateLimit-Limit", strconv.FormatInt(maxPerMinute, 10))
				rem := maxPerMinute - count
				if rem < 0 {
					rem = 0
				}
				w.Header().Set("X-RateLimit-Remaining", strconv.FormatInt(rem, 10))
				if count > maxPerMinute {
					w.Header().Set("Retry-After", "60")
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"error":"rate limit exceeded"}`))
					return
				}
			}

			next.ServeHTTP(w, r)
		})
	}
}

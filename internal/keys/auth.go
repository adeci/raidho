package keys

import (
	"context"
	"net/http"
	"strings"
)

type ctxKey struct{}

// Either header may carry the key: some clients send both, one of them with
// an unrelated value.
func (k *Keys) authenticate(r *http.Request) (Key, bool) {
	if auth := r.Header.Get("Authorization"); len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
		if key, ok := k.lookup(strings.TrimSpace(auth[7:])); ok {
			return key, true
		}
	}
	if v := strings.TrimSpace(r.Header.Get("X-Api-Key")); v != "" {
		if key, ok := k.lookup(v); ok {
			return key, true
		}
	}
	return Key{}, false
}

func (k *Keys) Require(deny http.HandlerFunc, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := k.authenticate(r)
		if !ok {
			deny(w, r)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, key)))
	})
}

func FromContext(ctx context.Context) (Key, bool) {
	key, ok := ctx.Value(ctxKey{}).(Key)
	return key, ok
}

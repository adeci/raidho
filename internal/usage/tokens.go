package usage

// A nil class was not reported. The classes other than Reasoning are
// disjoint.
type Tokens struct {
	// Input excludes cache reads and cache writes.
	Input     *int64 `json:"input"`
	CacheRead *int64 `json:"cache_read"`
	// CacheWrite holds short-TTL writes: 5 minutes on Anthropic, 30 on OpenAI.
	// CacheWriteLong holds long-TTL writes: 1 hour on Anthropic, 12 on OpenAI.
	CacheWrite     *int64 `json:"cache_write"`
	CacheWriteLong *int64 `json:"cache_write_long"`
	// Output includes Reasoning, which is never priced separately.
	Output    *int64 `json:"output"`
	Reasoning *int64 `json:"reasoning"`
}

func (t Tokens) Known() bool {
	return t.Input != nil || t.CacheRead != nil || t.CacheWrite != nil ||
		t.CacheWriteLong != nil || t.Output != nil || t.Reasoning != nil
}

// Context tiers are chosen by Prompt.
func (t Tokens) Prompt() int64 {
	return Val(t.Input) + Val(t.CacheRead) + Val(t.CacheWrite) + Val(t.CacheWriteLong)
}

func Val(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func count(p *int64) *int64 {
	if p == nil || *p < 0 {
		return nil
	}
	return p
}

func minus(a, b, c *int64) *int64 {
	if a == nil {
		return nil
	}
	n := *a - Val(b) - Val(c)
	if n < 0 {
		return nil
	}
	return &n
}

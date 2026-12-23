package server

type tokens struct {
	Calls      int64 `json:"calls"`
	Input      int64 `json:"input"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
	Output     int64 `json:"output"`
	Thinking   int64 `json:"thinking"`
}

// Total counts every token once; Thinking is part of Output.
func (t tokens) Total() int64 { return t.Input + t.CacheRead + t.CacheWrite + t.Output }

func (t *tokens) add(o tokens) {
	t.Calls += o.Calls
	t.Input += o.Input
	t.CacheRead += o.CacheRead
	t.CacheWrite += o.CacheWrite
	t.Output += o.Output
	t.Thinking += o.Thinking
}

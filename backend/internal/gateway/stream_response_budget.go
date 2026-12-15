package gateway

// Count wire bytes only. Buffer owners enforce their own retained-size limits;
// this layer must not parse deltas or keep a second copy of output-item state.
type streamResponseBudget struct {
	total int
	limit *responseLimit
}

func (b *streamResponseBudget) take(eventBytes, wireBytes int) error {
	if eventBytes > maxResponseEventBytes || wireBytes > b.limit.streamLimitBytes()-b.total {
		return b.exceeded()
	}
	b.total += wireBytes
	return nil
}

func (b *streamResponseBudget) exceeded() error {
	b.limit.trip()
	return errResponseTooLarge
}

func checkResponseEvent(data []byte) error {
	if len(data) > maxResponseEventBytes {
		return errResponseTooLarge
	}
	return nil
}

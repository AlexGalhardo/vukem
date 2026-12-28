package queue

// Stored counts the waiting and the running messages, as the conformance suite wants.
func (d *Memory) Stored() int {
	d.mu.Lock()
	defer d.mu.Unlock()

	return len(d.ready) + len(d.reserved)
}

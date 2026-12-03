package main

// A fresh valid snapshot establishes intent. A successful aggregate is not
// reapplied until it changes; a failed action can be retried on a fresh snapshot.
type policy struct {
	applied bool
	muted   bool
}

func (p *policy) observe(count int, act func(bool) error) error {
	if count < 0 {
		return nil
	}
	desired := count > 0
	if p.applied && p.muted == desired {
		return nil
	}
	if err := act(desired); err != nil {
		// Even an unsuccessful helper may have partially applied the action.
		p.applied = false
		return err
	}
	p.applied, p.muted = true, desired
	return nil
}

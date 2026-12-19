package authn

import "time"

// SetThrottleClockForTest pins the throttle's clock (external tests).
func SetThrottleClockForTest(t *Throttle, now func() time.Time) { t.now = now }

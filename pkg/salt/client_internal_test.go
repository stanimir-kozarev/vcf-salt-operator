package salt

import (
	"testing"
	"time"
)

func TestLoginTimeout_OutlastsRaaSRejectionDelay(t *testing.T) {
	if loginTimeout <= 31*time.Second {
		t.Fatalf("loginTimeout %s must exceed the about 31 s RaaS takes to answer a wrong password", loginTimeout)
	}
}

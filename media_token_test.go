package amcore

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func restoredTokenClient(t *testing.T, acquired time.Time) *Client {
	t.Helper()
	fixture := newDispatchTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("unexpected request") }))
	session := fixture.Session()
	session.MediaUserToken = "stored"
	if !acquired.IsZero() {
		session.MediaUserTokenAcquiredAt = float64(acquired.Unix())
	}
	c, err := NewClient(fixture.Profile(), session, ClientOptions{HTTPClient: fixture.http})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRestoredMediaTokenHasFixedRefreshTime(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, age := range []time.Duration{0, 10 * time.Hour} {
			now := time.Now()
			var acquired time.Time
			if age != 0 {
				acquired = now.Add(-age)
			}
			c := restoredTokenClient(t, acquired)
			for range 2 {
				tok, got, deadline, err := c.MediaUserToken(context.Background(), false)
				if err != nil || tok != "stored" || !got.Equal(acquired) || !deadline.Equal(now.Add(mediaTokenTTL-age)) {
					t.Errorf("age %s, acquired %v, refresh in %v, err %v", age, got, deadline.Sub(now), err)
				}
				time.Sleep(time.Minute)
			}
		}
	})
}

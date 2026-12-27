package amsdk

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/ampapi/library"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

func TestLibraryReplayMethodsRouteThroughPersonalCallAndStorefront(t *testing.T) {
	t.Parallel()
	var refreshed atomic.Int32
	api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/storefronts/cn":
			io.WriteString(w, `{"data":[{"id":"cn","attributes":{"name":"China","defaultLanguageTag":"zh-Hans-CN","supportedLanguageTags":["zh-Hans-CN","en-GB"]}}]}`)
			return
		}
		if r.Header.Get("Media-User-Token") == "expired" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Media-User-Token") != "fresh" {
			t.Errorf("unexpected token %q on %s", r.Header.Get("Media-User-Token"), r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Query().Get("l") != "en-GB" {
			t.Errorf("expected resolved l=en-GB on %s, got %q", r.URL.Path, r.URL.Query().Get("l"))
		}
		switch r.URL.Path {
		case "/v1/me/music-summaries/search":
			switch r.URL.Query().Get("period") {
			case "year,all-time":
				io.WriteString(w, `{"data":[{"id":"year-2026","type":"music-summaries"}],"resources":{"music-summaries":{"year-2026":{"id":"year-2026","type":"music-summaries","attributes":{"period":"year","year":2026,"name":"2026"}}}}}`)
			case "month":
				if r.URL.Query().Get("with") == "emptyMonths" {
					io.WriteString(w, `{"data":[{"id":"month-2026-1","type":"music-summaries"}],"resources":{"music-summaries":{"month-2026-1":{"id":"month-2026-1","type":"music-summaries","attributes":{"period":"month","year":2026,"month":1,"name":"January"}}}}}`)
				} else {
					io.WriteString(w, `{"data":[{"id":"month-2026-1","type":"music-summaries","attributes":{"period":"month","year":2026,"month":1,"listenTimeInMinutes":500}}]}`)
				}
			}
		case "/v1/me/music-summaries/year-2026":
			if r.URL.Query().Get("format[resources]") == "map" {
				io.WriteString(w, `{"data":[{"id":"year-2026","type":"music-summaries"}],"resources":{"music-summaries":{"year-2026":{"id":"year-2026","type":"music-summaries","attributes":{"period":"year","year":2026,"listenTimeInMinutes":10000}}}}}`)
			} else {
				io.WriteString(w, `{"data":[{"id":"year-2026","type":"music-summaries","attributes":{"period":"year","year":2026,"dailyAverageListenTimeInMinutes":27}}]}`)
			}
		case "/v1/me/music-summaries/month-2026-1":
			io.WriteString(w, `{"data":[{"id":"month-2026-1","type":"music-summaries"}],"resources":{"music-summaries":{"month-2026-1":{"id":"month-2026-1","type":"music-summaries","attributes":{"period":"month","year":2026,"month":1,"listenTimeInMinutes":500}}}}}`)
		case "/v1/me/music-summaries/all-time":
			io.WriteString(w, `{"data":[{"id":"all-time","type":"music-summaries"}],"resources":{"music-summaries":{"all-time":{"id":"all-time","type":"music-summaries","attributes":{"period":"all-time","listenTimeInMinutes":90000}}}}}`)
		case "/v1/me/music-summaries/all-time/view/top-artists":
			io.WriteString(w, `{"data":[{"id":"a1","type":"artist-period-summaries","attributes":{"listenTimeInMinutes":1200},"relationships":{"artist":{"data":[{"id":"1","type":"artists","attributes":{"name":"Artist 1"}}]}}}]}`)
		case "/v1/me/music-summaries/milestones":
			io.WriteString(w, `{"data":[{"id":"ms-1","type":"music-summaries-milestones","attributes":{"kind":"listen-time","status":"achieved","value":"5000"}}]}`)
		case "/v1/me/music-summaries/year-2026/share-asset":
			io.WriteString(w, `{"results":{"share-asset":{"url":"https://img/{w}x{h}.{f}"}}}`)
		default:
			http.NotFound(w, r)
		}
	})

	active := true
	d := NewData(DataConfig{
		Scope:   playback.Scope{AccountID: "acct-1", Storefront: "CN"},
		API:     api,
		Current: func() bool { return active },
		MediaUserToken: func(_ context.Context, refresh bool) (string, error) {
			if refresh {
				refreshed.Add(1)
				return "fresh", nil
			}
			if refreshed.Load() > 0 {
				return "fresh", nil
			}
			return "expired", nil
		},
	})

	ctx := t.Context()
	lib := d.Library()
	opts := library.ReplayOptions{Language: "en-US"}

	idx, err := lib.ReplayIndex(ctx, opts)
	if err != nil || idx.DefaultPeriodID != "year-2026" || refreshed.Load() != 1 {
		t.Fatalf("ReplayIndex = %+v, err=%v, refreshes=%d", idx, err, refreshed.Load())
	}
	if m, err := lib.ReplayMonths(ctx, 2026, opts); err != nil || m.DefaultMonth != 1 {
		t.Fatalf("ReplayMonths = %+v, err=%v", m, err)
	}
	if ab, err := lib.ReplayMonthsAbridged(ctx, 2026, opts); err != nil || len(ab) != 1 || ab[0].ListenTimeInMinutes != 500 {
		t.Fatalf("ReplayMonthsAbridged = %+v, err=%v", ab, err)
	}
	if yr, err := lib.ReplayYear(ctx, 2026, opts); err != nil || yr.DailyAverageListenTimeInMinutes != 27 {
		t.Fatalf("ReplayYear = %+v, err=%v", yr, err)
	}
	if mo, err := lib.ReplayMonth(ctx, 2026, 1, opts); err != nil || mo.ListenTimeInMinutes != 500 {
		t.Fatalf("ReplayMonth = %+v, err=%v", mo, err)
	}
	if at, err := lib.ReplayAllTime(ctx, opts); err != nil || at.ListenTimeInMinutes != 90000 {
		t.Fatalf("ReplayAllTime = %+v, err=%v", at, err)
	}
	if vp, err := lib.ReplayViewPage(ctx, "all-time", "top-artists", library.ReplayViewOptions{Language: "en-US"}); err != nil || len(vp.Items) != 1 {
		t.Fatalf("ReplayViewPage = %+v, err=%v", vp, err)
	}
	if ms, err := lib.ReplayMilestones(ctx, 2026, opts); err != nil || len(ms) != 1 || ms[0].Value != "5000" {
		t.Fatalf("ReplayMilestones = %+v, err=%v", ms, err)
	}
	if sa, err := lib.ReplayShareAsset(ctx, "year-2026", library.ReplayShareAssetOptions{Language: "en-US", AssetKind: "yearly-summary"}); err != nil || sa.URL != "https://img/1080x1920.png" {
		t.Fatalf("ReplayShareAsset = %+v, err=%v", sa, err)
	}

	active = false
	if _, err := lib.ReplayIndex(ctx, opts); !errors.Is(err, ErrStaleAccount) {
		t.Fatalf("expected ErrStaleAccount after identity deactivated, got %v", err)
	}
}

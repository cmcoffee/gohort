package customapps

// app.notify: the page telling the person using it something, in gohort's
// notifications (the bell), as a script's notify does from an action, and
// by email or phone when they chose that (appscript.TellPerson). It goes to
// the person using the page and nobody else: a page acts for whoever has it
// open. A test load (try_page, a page check) sends nothing.
//
//	POST notify   {title, body}

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/tools/appscript"
)

// pageNotifyPerHour is how many notices one person's pages of one app may
// send in an hour: enough for a page that tells of each thing that finished,
// few enough that a page looping on a timer cannot flood anyone. Repeats of
// one title already fold into one notice with a count.
const pageNotifyPerHour = 20

// pageNotifies is when each person's pages of each app sent, within the hour.
var pageNotifies = struct {
	sync.Mutex
	at map[string][]time.Time
}{at: map[string][]time.Time{}}

// pageNotifyRoom takes one of the hour's notices for key, false when they are
// spent.
func pageNotifyRoom(key string, now time.Time) bool {
	pageNotifies.Lock()
	defer pageNotifies.Unlock()
	kept := pageNotifies.at[key][:0]
	for _, t := range pageNotifies.at[key] {
		if now.Sub(t) < time.Hour {
			kept = append(kept, t)
		}
	}
	if len(kept) >= pageNotifyPerHour {
		pageNotifies.at[key] = kept
		return false
	}
	pageNotifies.at[key] = append(kept, now)
	return true
}

func (T *CustomApps) pageNotifyRoutes() {
	T.HandleFunc("/{slug}/notify", appPost(T, T.pageNotify))
}

// pageNotifyIn is one notice: what happened in a line, and the detail.
type pageNotifyIn struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

func (T *CustomApps) pageNotify(a *appCall, in pageNotifyIn) (any, error) {
	if strings.TrimSpace(in.Title) == "" {
		return nil, jsonapi.BadRequest("app.notify needs a title: what happened, in a line")
	}
	// A test load runs as the person on scratch records: what it would tell
	// them is not news.
	if _, ok := checkScratchOf(a.R); ok {
		return map[string]any{"sent": false, "test": true}, nil
	}
	if _, isCheck, _ := appCheckScratch(a.R, a.spec, a.owner); isCheck {
		return map[string]any{"sent": false, "test": true}, nil
	}
	if !pageNotifyRoom(a.User+"\x00"+a.owner+"\x00"+a.spec.Slug, time.Now()) {
		return nil, jsonapi.Status(http.StatusTooManyRequests, fmt.Sprintf("app.notify: this app's page has sent %d notices in the last hour, the most it may; put the rest in one notice's body", pageNotifyPerHour))
	}
	count, first := appscript.TellPerson(a.User, a.owner, a.spec.Slug, in.Title, in.Body, "")
	if count == 0 {
		return nil, jsonapi.Status(http.StatusServiceUnavailable, "notifications are not available here")
	}
	return map[string]any{"sent": true, "count": count, "forwarded": first}, nil
}

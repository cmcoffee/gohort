// Page verification: load a page in the shared headless browser and
// report what happened client-side — console errors, uncaught
// exceptions, failed requests, and a caller-supplied DOM probe. This is
// the observing half of core.CheckPageAsUser (which mints the auth
// session); Builder's app_def action=verify is the consumer.
package browser

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/cmcoffee/gohort/core/appcheck"
	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"

	. "github.com/cmcoffee/gohort/core"
)

func init() {
	BrowserCheckPage = CheckPage
}

// checkMaxEvents caps each collected list so a page stuck in an error
// loop (a setInterval that throws every tick) can't balloon the report.
const checkMaxEvents = 20

// checkQuietWindow is how long the network must stay quiet (no request
// started, none in flight) before a check takes its snapshot.
const checkQuietWindow = time.Second

// checkQuietMax bounds the wait for that quiet on a page that keeps starting
// requests, so a poll cannot hold the check to its full deadline.
const checkQuietMax = 5 * time.Second

// checkMaxRequests caps the full request log — roomier than the error
// lists because a normal page load makes many requests and callers scan
// this list for specific endpoints.
const checkMaxRequests = 200

// CheckPage loads target with the shared headless browser and reports
// the client-side result. Wrapped in the same outer-budget guard as
// fetch: a wedged Chromium returns a clear error instead of hanging the
// caller alongside it.
func CheckPage(target string, cookies []PageCheckCookie, probeJS string, insecureTLS bool) (*PageCheckReport, error) {
	budget := browsePageTotalBudget()
	type result struct {
		rep *PageCheckReport
		err error
	}
	ch := make(chan result, 1)
	go func() {
		rep, err := shared.checkPage(target, cookies, probeJS, insecureTLS)
		ch <- result{rep: rep, err: err}
	}()
	select {
	case r := <-ch:
		return r.rep, r.err
	case <-time.After(budget):
		Log("[browser] page check outer budget %v exceeded for %s: Chromium likely wedged", budget, target)
		return nil, fmt.Errorf("page check timed out after %v on %s: Chromium appears wedged; wait and retry, or restart the gohort process if it persists", budget, target)
	}
}

func (t *BrowsePageTool) checkPage(target string, cookies []PageCheckCookie, probeJS string, insecureTLS bool) (*PageCheckReport, error) {
	t.launch()
	if t.initErr != nil {
		return nil, t.initErr
	}
	t.mu.Lock()
	b := t.browser
	t.mu.Unlock()

	// A throwaway context per call, as in fetchImpl: no cookies or storage
	// carried between users of the one shared profile. And behind a guard of
	// its own: the shared one refuses every non-public address, the
	// dashboard on loopback included, so since the guard arrived every check
	// of this server's own pages came back a 502 (an app's verify could
	// never pass). This one admits exactly the address being checked, and
	// otherwise refuses what the shared one refuses; the agents' browsing
	// keeps the shared guard.
	inc, stop, err := t.checkContext(b, target)
	if err != nil {
		return nil, fmt.Errorf("creating browser context: %w", err)
	}
	defer stop()
	defer inc.Close()
	page, err := inc.Page(proto.TargetCreateTarget{})
	if err != nil {
		return nil, fmt.Errorf("creating browser page: %w", err)
	}
	defer page.MustClose()

	if insecureTLS {
		// The dashboard's loopback cert is self-signed; scope the trust
		// to this page's CDP session, not the shared browser.
		if err := (proto.SecuritySetIgnoreCertificateErrors{Ignore: true}).Call(page); err != nil {
			return nil, fmt.Errorf("accepting local certificate: %w", err)
		}
	}
	if len(cookies) > 0 {
		var cps []*proto.NetworkCookieParam
		for _, c := range cookies {
			cps = append(cps, &proto.NetworkCookieParam{
				Name: c.Name, Value: c.Value, Domain: c.Domain, Path: c.Path,
				Secure: c.Secure, HTTPOnly: c.HTTPOnly,
			})
		}
		if err := page.SetCookies(cps); err != nil {
			return nil, fmt.Errorf("setting session cookie: %w", err)
		}
	}

	rep := &PageCheckReport{}
	var mu sync.Mutex
	// pending tracks requests the page has sent whose responses haven't
	// arrived yet (keyed by CDP request id). A data endpoint backed by a
	// slow script can outlive the idle wait — without this the report
	// claims the endpoint was "never fetched" when it was merely slow.
	pending := map[proto.NetworkRequestID]string{}
	// lastStart is when the page last began a request, for the quiet
	// wait below.
	var lastStart time.Time
	appendCapped := func(list *[]string, s string) {
		if s = strings.TrimSpace(s); s == "" || len(*list) >= checkMaxEvents {
			return
		}
		*list = append(*list, s)
	}
	// Event collection runs for the page's whole life; rod auto-enables
	// the Runtime/Network domains for the subscribed event types. The
	// wait func returns when the page (and its CDP session) closes.
	wait := page.EachEvent(
		func(e *proto.RuntimeConsoleAPICalled) {
			if e.Type != proto.RuntimeConsoleAPICalledTypeError {
				return
			}
			var parts []string
			for _, a := range e.Args {
				parts = append(parts, remoteObjText(a))
			}
			mu.Lock()
			appendCapped(&rep.ConsoleErrors, strings.Join(parts, " "))
			mu.Unlock()
		},
		func(e *proto.RuntimeExceptionThrown) {
			msg := ""
			if e.ExceptionDetails != nil {
				msg = e.ExceptionDetails.Text
				if e.ExceptionDetails.Exception != nil && e.ExceptionDetails.Exception.Description != "" {
					msg = strings.TrimSpace(msg + " " + e.ExceptionDetails.Exception.Description)
				}
			}
			mu.Lock()
			appendCapped(&rep.PageErrors, msg)
			mu.Unlock()
		},
		func(e *proto.NetworkRequestWillBeSent) {
			if e.Request == nil || strings.HasPrefix(e.Request.URL, "data:") {
				return
			}
			mu.Lock()
			pending[e.RequestID] = e.Request.URL
			lastStart = time.Now()
			mu.Unlock()
		},
		func(e *proto.NetworkLoadingFailed) {
			mu.Lock()
			u, ok := pending[e.RequestID]
			delete(pending, e.RequestID)
			// Canceled loads (navigation churn, aborted fetches) are
			// browser noise; real transport failures are app defects.
			// One cut by the machine's network changing is neither: it
			// says nothing about the page, and counted, it refused an
			// install for the framework's own long poll.
			if ok && !e.Canceled {
				if hostNetworkFailure(e.ErrorText) {
					Debug("[pagecheck] not counted against the page: %s → %s (the checker's network changed)", u, e.ErrorText)
				} else {
					appendCapped(&rep.FailedRequests, fmt.Sprintf("%s → request failed: %s", u, e.ErrorText))
				}
			}
			mu.Unlock()
		},
		func(e *proto.NetworkResponseReceived) {
			if e.Response == nil {
				return
			}
			mu.Lock()
			delete(pending, e.RequestID)
			if len(rep.Requests) < checkMaxRequests {
				rep.Requests = append(rep.Requests, PageRequest{URL: e.Response.URL, Status: e.Response.Status})
			}
			if e.Response.Status >= 400 {
				appendCapped(&rep.FailedRequests, fmt.Sprintf("%s → HTTP %d", e.Response.URL, e.Response.Status))
			}
			mu.Unlock()
		},
	)
	go wait()

	// Every frame counts the WebGL contexts it asks for and is refused
	// (checkWebGLCounter), read back below.
	if _, err := page.EvalOnNewDocument(checkWebGLCounter); err != nil {
		Debug("[browser] page check: could not watch for WebGL: %v", err)
	}

	navErr := rod.Try(func() {
		page.Timeout(browsePageNavTimeout()).MustNavigate(target)
		// Let scripts, section mounts, and data-source fetches settle;
		// ignore timeout — report whatever state the page reached.
		_ = page.Timeout(browsePageIdleWait()).WaitIdle(500 * time.Millisecond)
	})
	if navErr != nil {
		msg := navErr.Error()
		if te, ok := navErr.(*rod.TryError); ok {
			if inner, isErr := te.Value.(error); isErr {
				msg = inner.Error()
			} else {
				msg = fmt.Sprintf("%v", te.Value)
			}
		}
		return nil, fmt.Errorf("navigation failed: %s", msg)
	}

	// Grace period for in-flight responses: WaitIdle can time out while a
	// slow data endpoint (a script making several sequential external
	// fetches) is still working. Wait up to one HTTPRequestTimeout more for
	// pending requests to land before snapshotting, so a slow-but-working
	// source reports its real response instead of showing as unfetched.
	// Bounded well under the outer budget (3×HTTPRequestTimeout).
	//
	// And for the network to go QUIET, not just empty: nothing in flight AND
	// nothing new started for checkQuietWindow. WaitIdle only waits for the
	// main thread to idle, which comes before a framed document has loaded,
	// and that document's load-time fetch is bridged through this page by
	// message, so it starts later still. Breaking the moment nothing was in
	// flight snapshotted before it began, and a page that did fetch its data
	// on load was reported as never having fetched it. The window counts from
	// the idle wait too, so a page that is already quiet pays it once, and a
	// page that never goes quiet (a fast poll) stops waiting for it after
	// checkQuietMax, as soon as nothing is in flight.
	settled := time.Now()
	for deadline := settled.Add(HTTPRequestTimeout()); ; {
		mu.Lock()
		n, last := len(pending), lastStart
		mu.Unlock()
		now := time.Now()
		if checkSettled(now, settled, last, n) || now.After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	if steps, isSteps := appcheck.DecodeStepsProbe(probeJS); isSteps {
		// A page check's steps (check_steps.go): run by the browser in every
		// frame, the result handed back where a probe's would be.
		res := runCheckSteps(page, steps)
		b, _ := json.Marshal(res)
		mu.Lock()
		rep.ProbeJSON = string(b)
		mu.Unlock()
	} else if probeJS != "" {
		if obj, err := page.Eval(probeJS); err == nil && obj != nil {
			mu.Lock()
			rep.ProbeJSON = obj.Value.Str()
			mu.Unlock()
		} else if err != nil {
			mu.Lock()
			appendCapped(&rep.PageErrors, "verification probe failed: "+err.Error())
			mu.Unlock()
		}
	}
	if obj, err := page.Eval(`() => document.body ? document.body.innerText : ''`); err == nil && obj != nil {
		mu.Lock()
		rep.BodyText = strings.TrimSpace(obj.Value.Str())
		mu.Unlock()
	}
	webglDenied := 0
	if obj, err := page.Eval(checkWebGLRead); err == nil && obj != nil {
		webglDenied += obj.Value.Int()
	}
	// The page as a person sees it. JPEG, so a long page stays small enough to
	// hand a model to look at.
	quality := 70
	if shot, err := page.Screenshot(true, &proto.PageCaptureScreenshot{Format: proto.PageCaptureScreenshotFormatJpeg, Quality: &quality}); err == nil {
		mu.Lock()
		rep.Screenshot = shot
		mu.Unlock()
	}
	// A sandboxed frame has no origin, so the page's own script cannot read
	// it; the browser's protocol can. An app's page lives in one.
	if frames, err := page.Elements("iframe"); err == nil {
		for _, el := range frames {
			if len(rep.FrameTexts) >= checkMaxEvents {
				break
			}
			fr, err := el.Frame()
			if err != nil || fr == nil {
				continue
			}
			if obj, err := fr.Eval(`() => document.body ? document.body.innerText : ''`); err == nil && obj != nil {
				mu.Lock()
				rep.FrameTexts = append(rep.FrameTexts, strings.TrimSpace(obj.Value.Str()))
				mu.Unlock()
			}
			if obj, err := fr.Eval(checkWebGLRead); err == nil && obj != nil {
				webglDenied += obj.Value.Int()
			}
		}
	}

	// Snapshot under the lock: the event goroutine stays live until the
	// deferred close, so hand back a copy it can't keep appending to.
	mu.Lock()
	out := &PageCheckReport{
		ConsoleErrors:  append([]string(nil), rep.ConsoleErrors...),
		PageErrors:     append([]string(nil), rep.PageErrors...),
		FailedRequests: append([]string(nil), rep.FailedRequests...),
		Requests:       append([]PageRequest(nil), rep.Requests...),
		ProbeJSON:      rep.ProbeJSON,
		BodyText:       rep.BodyText,
		FrameTexts:     append([]string(nil), rep.FrameTexts...),
		Screenshot:     rep.Screenshot,
		WebGLDenied:    webglDenied,
	}
	for _, u := range pending {
		if len(out.PendingRequests) >= checkMaxEvents {
			break
		}
		out.PendingRequests = append(out.PendingRequests, u)
	}
	mu.Unlock()
	return out, nil
}

// checkWebGLCounter runs in every frame before its own scripts: it counts
// each WebGL context the frame asks for and is refused. This browser starts
// without a GPU and draws 3D in software, so today the count is 0; a
// Chromium that drops that fallback refuses every one, and the count is how
// a check then tells a 3D page it cannot draw from a page that is broken.
const checkWebGLCounter = `(() => {
  try {
    const p = HTMLCanvasElement.prototype, get = p.getContext;
    p.getContext = function (type) {
      const ctx = get.apply(this, arguments);
      if (!ctx && /webgl/i.test(String(type))) {
        window.__checkWebGLDenied = (window.__checkWebGLDenied || 0) + 1;
      }
      return ctx;
    };
  } catch (e) {}
})()`

// checkWebGLRead is the frame's count of refused WebGL contexts.
const checkWebGLRead = `() => window.__checkWebGLDenied || 0`

// checkSettled reports whether a page check may take its snapshot: nothing
// in flight, and no request started for checkQuietWindow, counted from
// settled (the end of the idle wait) when the last one began before it.
// Past checkQuietMax from settled, nothing in flight is enough.
func checkSettled(now, settled, lastStart time.Time, inFlight int) bool {
	if inFlight > 0 {
		return false
	}
	if lastStart.Before(settled) {
		lastStart = settled
	}
	return now.Sub(lastStart) >= checkQuietWindow || now.Sub(settled) >= checkQuietMax
}

// remoteObjText renders one console argument for the report: the
// human-readable description when the object has one, else the raw
// JSON value.
func remoteObjText(o *proto.RuntimeRemoteObject) string {
	if o == nil {
		return ""
	}
	if o.Description != "" {
		return o.Description
	}
	return o.Value.String()
}

// checkContext is a browser context for one page check, proxied through a
// guard that admits the checked page's own host and port as well as what
// the shared guard admits. stop ends that guard.
func (t *BrowsePageTool) checkContext(b *rod.Browser, target string) (*rod.Browser, func(), error) {
	also, err := onlyAddress(target)
	if err != nil {
		return nil, nil, err
	}
	guard, stop, err := serveDialGuard(&dialGuard{also: also})
	if err != nil {
		return nil, nil, err
	}
	res, err := proto.TargetCreateBrowserContext{ProxyServer: "http://" + guard, ProxyBypassList: "<-loopback>"}.Call(b)
	if err != nil {
		stop()
		return nil, nil, err
	}
	ctx := *b
	ctx.BrowserContextID = res.BrowserContextID
	return &ctx, stop, nil
}

// onlyAddress admits the host and port target names, and nothing else.
func onlyAddress(target string) (func(ip net.IP, port string) bool, error) {
	u, err := url.Parse(target)
	if err != nil {
		return nil, err
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	want := net.ParseIP(u.Hostname())
	if want == nil && u.Hostname() == "localhost" {
		want = net.IPv4(127, 0, 0, 1)
	}
	return func(ip net.IP, p string) bool {
		return want != nil && p == port && ip.Equal(want)
	}, nil
}

// hostNetworkFailure reports whether a request failed because of the
// checking machine's network, not the page: Chrome ends whatever is in
// flight when an interface comes or goes (ERR_NETWORK_CHANGED) or the
// network is suspended. A page that is checked over loopback cannot cause
// either.
func hostNetworkFailure(errText string) bool {
	switch strings.TrimSpace(errText) {
	case "net::ERR_NETWORK_CHANGED", "net::ERR_NETWORK_IO_SUSPENDED":
		return true
	}
	return false
}

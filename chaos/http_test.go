package chaos_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/ironpark/homun/chaos"
)

func TestHTTPControllerQueueCompactionChurn(t *testing.T) {
	const totalFaults = 140 // > 64*2 to exercise head > 64 && head*2 >= len(queue) compaction
	ctrl := chaos.NewHTTPController()
	pattern := []chaos.HTTPFault{
		{Kind: chaos.HTTPFaultNone},
		{Kind: chaos.HTTPFaultStatus, StatusCode: http.StatusServiceUnavailable},
		{Kind: chaos.HTTPFaultConnReset},
		{Kind: chaos.HTTPFaultTimeout},
	}
	for i := range totalFaults {
		ctrl.Enqueue(pattern[i%len(pattern)])
	}

	rt := ctrl.Wrap(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader([]byte("ok"))),
			Request:    req,
		}, nil
	}))

	for i := range totalFaults {
		want := pattern[i%len(pattern)]
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.test/churn", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, rtErr := rt.RoundTrip(req)
		switch want.Kind {
		case chaos.HTTPFaultNone:
			if rtErr != nil || resp == nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("step %d: got resp=%v err=%v, want 200 OK", i, resp, rtErr)
			}
			_ = resp.Body.Close()
		case chaos.HTTPFaultStatus:
			if rtErr != nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("step %d: got resp=%v err=%v, want 503", i, resp, rtErr)
			}
			_ = resp.Body.Close()
		case chaos.HTTPFaultConnReset:
			if !errors.Is(rtErr, chaos.ErrHTTPConnReset) {
				t.Fatalf("step %d: got err=%v, want ErrHTTPConnReset", i, rtErr)
			}
		case chaos.HTTPFaultTimeout:
			if !errors.Is(rtErr, context.DeadlineExceeded) {
				t.Fatalf("step %d: got err=%v, want DeadlineExceeded", i, rtErr)
			}
		}
	}

	st := ctrl.Stats()
	if st.Total != totalFaults || st.Injected != totalFaults-totalFaults/4 || st.ByKind[chaos.HTTPFaultNone] != totalFaults/4 {
		t.Fatalf("unexpected stats after compaction churn: %+v", st)
	}
}

func TestHTTPInnerRoundTripErrorOnTruncatedAndAmbiguous(t *testing.T) {
	innerErr := errors.New("upstream dial failed")
	for _, tc := range []struct {
		name  string
		fault chaos.HTTPFault
	}{
		{"truncated_body", chaos.HTTPFault{Kind: chaos.HTTPFaultTruncatedBody, TruncateBytes: 4}},
		{"ambiguous_commit", chaos.HTTPFault{Kind: chaos.HTTPFaultAmbiguousCommit}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := chaos.NewHTTPController(tc.fault)
			rt := ctrl.Wrap(roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, innerErr
			}))
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://example.test/fail", nil)
			resp, err := rt.RoundTrip(req)
			if resp != nil || !errors.Is(err, innerErr) {
				t.Fatalf("RoundTrip = (%v, %v), want (nil, %v)", resp, err, innerErr)
			}
			st := ctrl.Stats()
			if st.Total != 1 || st.Injected != 0 || st.Ambiguous != 0 || st.ByKind[tc.fault.Kind] != 0 {
				t.Fatalf("inner RoundTrip error must not count as injected/ambiguous: %+v", st)
			}
		})
	}
}

func TestHTTPFaultStatusInformational304AndUnknown599(t *testing.T) {
	cases := []struct {
		name       string
		code       int
		wantStatus string
		wantBody   string
		wantNoBody bool
	}{
		{name: "100_continue", code: http.StatusContinue, wantStatus: "100 Continue", wantNoBody: true},
		{name: "102_processing", code: http.StatusProcessing, wantStatus: "102 Processing", wantNoBody: true},
		{name: "304_not_modified", code: http.StatusNotModified, wantStatus: "304 Not Modified", wantNoBody: true},
		{name: "599_unknown_code", code: 599, wantStatus: "599", wantBody: "599\n", wantNoBody: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := chaos.NewHTTPController(chaos.HTTPFault{
				Kind:       chaos.HTTPFaultStatus,
				StatusCode: tc.code,
			})
			rt := ctrl.Wrap(roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("backend should not be called on HTTPFaultStatus")
				return nil, nil
			}))
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.test/status", nil)
			resp, err := rt.RoundTrip(req)
			if err != nil {
				t.Fatalf("RoundTrip error: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != tc.code || resp.Status != tc.wantStatus {
				t.Fatalf("status = (%d, %q), want (%d, %q)", resp.StatusCode, resp.Status, tc.code, tc.wantStatus)
			}
			body, rErr := io.ReadAll(resp.Body)
			if rErr != nil {
				t.Fatalf("ReadAll error: %v", rErr)
			}
			if tc.wantNoBody {
				if resp.ContentLength != 0 || len(body) != 0 {
					t.Fatalf("expected empty body for %d, got contentLen=%d body=%q", tc.code, resp.ContentLength, string(body))
				}
			} else {
				if string(body) != tc.wantBody || resp.ContentLength != int64(len(tc.wantBody)) {
					t.Fatalf("body = %q (contentLen=%d), want %q", string(body), resp.ContentLength, tc.wantBody)
				}
			}
		})
	}
}

func TestHTTPTruncatedReadCloserZeroLenAndNilRead(t *testing.T) {
	ctrl := chaos.NewHTTPController(chaos.HTTPFault{
		Kind:          chaos.HTTPFaultTruncatedBody,
		TruncateBytes: 3,
	})
	rt := ctrl.Wrap(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader([]byte("abcdef"))),
			Request:    req,
		}, nil
	}))

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.test/trunc", nil)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip error: %v", err)
	}
	defer resp.Body.Close()

	// Read(nil) and Read([]byte{}) while remaining > 0 must return (0, nil) without consuming bytes.
	if n, err := resp.Body.Read(nil); n != 0 || err != nil {
		t.Fatalf("Read(nil) with remaining>0 = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := resp.Body.Read([]byte{}); n != 0 || err != nil {
		t.Fatalf("Read(empty) with remaining>0 = (%d, %v), want (0, nil)", n, err)
	}

	// Read the 3 allowed bytes, then verify subsequent Read(nil) and Read(buf) yield io.ErrUnexpectedEOF.
	buf := make([]byte, 8)
	n, err := resp.Body.Read(buf)
	if err != nil || string(buf[:n]) != "abc" {
		t.Fatalf("Read(buf) = (%q, %v), want (\"abc\", nil)", string(buf[:n]), err)
	}
	if n2, err2 := resp.Body.Read(nil); n2 != 0 || !errors.Is(err2, io.ErrUnexpectedEOF) {
		t.Fatalf("Read(nil) after exhaustion = (%d, %v), want (0, io.ErrUnexpectedEOF)", n2, err2)
	}
}

func TestHTTPInvalidArgPanicsAndNilBaseFallback(t *testing.T) {
	mustPanic := func(name string, fn func()) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("%s: expected panic, did not panic", name)
				}
			}()
			fn()
		})
	}

	var nilCtrl *chaos.HTTPController
	ctrl := chaos.NewHTTPController()

	mustPanic("GenHTTPFault_neg_NoneWeight", func() { chaos.GenHTTPFault(chaos.HTTPFaultConfig{NoneWeight: -1}) })
	mustPanic("GenHTTPFault_neg_StatusWeight", func() { chaos.GenHTTPFault(chaos.HTTPFaultConfig{StatusWeight: -1}) })
	mustPanic("GenHTTPFault_neg_ConnResetWeight", func() { chaos.GenHTTPFault(chaos.HTTPFaultConfig{ConnResetWeight: -1}) })
	mustPanic("GenHTTPFault_neg_TimeoutWeight", func() { chaos.GenHTTPFault(chaos.HTTPFaultConfig{TimeoutWeight: -1}) })
	mustPanic("GenHTTPFault_neg_TruncatedBodyWeight", func() { chaos.GenHTTPFault(chaos.HTTPFaultConfig{TruncatedBodyWeight: -1}) })
	mustPanic("GenHTTPFault_neg_AmbiguousCommitWeight", func() { chaos.GenHTTPFault(chaos.HTTPFaultConfig{AmbiguousCommitWeight: -1}) })
	mustPanic("GenHTTPFault_neg_MaxTruncateBytes", func() { chaos.GenHTTPFault(chaos.HTTPFaultConfig{MaxTruncateBytes: -1}) })
	mustPanic("GenHTTPFault_status_lt_100", func() { chaos.GenHTTPFault(chaos.HTTPFaultConfig{StatusCodes: []int{99}}) })
	mustPanic("GenHTTPFault_status_gt_599", func() { chaos.GenHTTPFault(chaos.HTTPFaultConfig{StatusCodes: []int{600}}) })
	mustPanic("Wrap_nil_ctrl", func() { nilCtrl.Wrap(http.DefaultTransport) })
	mustPanic("HTTPFaultAction_nil_getCtrl", func() {
		chaos.HTTPFaultAction[struct{}, struct{}](nil, chaos.DefaultHTTPFaultConfig())
	})
	mustPanic("HTTPFaultAction_neg_ActionWeight", func() {
		chaos.HTTPFaultAction[struct{}, struct{}](func(struct{}) *chaos.HTTPController { return ctrl }, chaos.HTTPFaultConfig{ActionWeight: -1})
	})

	// Wrap(nil) falls back to http.DefaultTransport without panicking.
	if wrapped := ctrl.Wrap(nil); wrapped == nil {
		t.Fatal("Wrap(nil) returned nil RoundTripper")
	}
}

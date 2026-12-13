package phabfeedback

import (
	"bytes"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func statusRevision(status string) map[string]any {
	record := revision(1)
	fields, _ := mapValue(record["fields"])
	fields["status"] = map[string]any{"value": status}
	fields["isDraft"] = status == "draft"
	return record
}

func revisionStatusResponse(status string) []byte {
	return conduitResult(map[string]any{"data": []any{statusRevision(status)}})
}

func authorIdentityResponse() []byte {
	return conduitResult(map[string]any{"phid": "PHID-USER-author"})
}

func webIdentityResponse(phid string) []byte {
	payload := response(map[string]any{
		"aphlict-listen": []any{map[string]any{
			"subscriptions": []string{"PHID-DREV-other", phid},
		}},
	})
	return []byte(`<input name="__csrf__" value="B@csrf123"><data data-javelin-init-kind="behaviors" data-javelin-init-data="` +
		html.EscapeString(string(payload)) + `"></data>`)
}

func authorEditResponse() []byte {
	return conduitResult(map[string]any{
		"object":       map[string]any{"id": 1, "phid": "PHID-DREV-1"},
		"transactions": []any{map[string]any{"phid": "PHID-XACT-DREV-status"}},
	})
}

func assertNoStatusEdit(t *testing.T, requests []recordedRequest) {
	t.Helper()
	for _, request := range requests {
		if strings.HasSuffix(request.target, "/api/differential.revision.edit") {
			t.Fatal("status mutation was attempted")
		}
	}
}

func TestAuthorActionsSupportedTransitions(t *testing.T) {
	for _, action := range []string{"request-review", "plan-changes"} {
		target, err := authorActionTarget(action)
		if err != nil {
			t.Fatal(err)
		}
		for _, from := range fallbackStatusConstraints["open"] {
			if from == target {
				continue
			}
			t.Run(action+"/"+from, func(t *testing.T) {
				service, transport := serviceWith(
					authorIdentityResponse(), revisionStatusResponse(from), revisionStatusResponse(from),
					authorEditResponse(), revisionStatusResponse(target),
				)
				result, err := service.changeAuthorStatus("D1", action)
				if err != nil || result.Outcome != "verified" || !result.Attempted ||
					!result.Accepted || !result.Verified || result.PriorStatus != from || result.ObservedStatus != target {
					t.Fatalf("status action = %#v, %v", result, err)
				}
				for _, request := range transport.requests {
					if !strings.Contains(request.target, "/api/") || request.headers.Get("Cookie") != "" {
						t.Fatal("standalone action required web credentials")
					}
				}
				var params struct {
					ObjectIdentifier string `json:"objectIdentifier"`
					Transactions     []struct {
						Type  string `json:"type"`
						Value bool   `json:"value"`
					} `json:"transactions"`
				}
				if err := json.Unmarshal([]byte(transport.requests[3].form(t).Get("params")), &params); err != nil {
					t.Fatal(err)
				}
				if params.ObjectIdentifier != "D1" || len(params.Transactions) != 1 ||
					params.Transactions[0].Type != action || !params.Transactions[0].Value {
					t.Fatalf("edit params = %#v", params)
				}
			})
		}
	}
}

func TestPlanChangesFromDraftPreservesConduitBroadcastFlag(t *testing.T) {
	planned := statusRevision("changes-planned")
	fields, _ := mapValue(planned["fields"])
	fields["isDraft"] = true
	service, _ := serviceWith(
		authorIdentityResponse(), revisionStatusResponse("draft"), revisionStatusResponse("draft"),
		authorEditResponse(), conduitResult(map[string]any{"data": []any{planned}}),
	)
	result, err := service.changeAuthorStatus("D1", "plan-changes")
	if err != nil || !result.Verified || result.ObservedStatus != "changes-planned" {
		t.Fatalf("valid changes-planned broadcast state was rejected: %#v, %v", result, err)
	}
}

func TestStatusEditAcceptsServerGeneratedTransactions(t *testing.T) {
	service, _ := serviceWith(
		authorIdentityResponse(), revisionStatusResponse("draft"), revisionStatusResponse("draft"),
		conduitResult(map[string]any{
			"object": map[string]any{"id": 1, "phid": "PHID-DREV-1"},
			"transactions": []any{
				map[string]any{"phid": "PHID-XACT-DREV-status"},
				map[string]any{"phid": "PHID-XACT-DREV-generated"},
			},
		}), revisionStatusResponse("needs-review"),
	)
	result, err := service.changeAuthorStatus("D1", "request-review")
	if err != nil || !result.Verified {
		t.Fatalf("server-generated transaction rejected: %#v, %v", result, err)
	}
}

func TestAuthorActionPreflightRejectsUnsafeStates(t *testing.T) {
	tests := []struct {
		name   string
		action string
		rev    map[string]any
		edit   func(map[string]any)
	}{
		{name: "request no-op", action: "request-review", rev: statusRevision("needs-review")},
		{name: "plan no-op", action: "plan-changes", rev: statusRevision("changes-planned")},
		{name: "published", rev: statusRevision("published")},
		{name: "abandoned", rev: statusRevision("abandoned")},
		{name: "unknown", rev: statusRevision("custom-state")},
		{name: "non-author draft", rev: statusRevision("draft"), edit: func(fields map[string]any) { fields["authorPHID"] = "PHID-USER-other" }},
		{name: "missing author", rev: statusRevision("needs-revision"), edit: func(fields map[string]any) { delete(fields, "authorPHID") }},
		{name: "missing draft", rev: statusRevision("needs-revision"), edit: func(fields map[string]any) { delete(fields, "isDraft") }},
		{name: "missing status", rev: statusRevision("needs-revision"), edit: func(fields map[string]any) { delete(fields, "status") }},
		{name: "invalid draft", rev: statusRevision("draft"), edit: func(fields map[string]any) { fields["isDraft"] = "true" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.edit != nil {
				fields, _ := mapValue(test.rev["fields"])
				test.edit(fields)
			}
			action := test.action
			if action == "" {
				action = "request-review"
			}
			service, transport := serviceWith(
				authorIdentityResponse(), conduitResult(map[string]any{"data": []any{test.rev}}),
			)
			result, err := service.changeAuthorStatus("D1", action)
			if err == nil || result.Attempted || result.Outcome != "blocked" {
				t.Fatalf("unsafe action = %#v, %v", result, err)
			}
			assertNoStatusEdit(t, transport.requests)
		})
	}
	service, transport := serviceWith(conduitResult(map[string]any{}))
	if _, err := service.changeAuthorStatus("D1", "request-review"); err == nil {
		t.Fatal("accepted missing token identity")
	}
	assertNoStatusEdit(t, transport.requests)
}

func TestCombinedActionChecksWebIdentityBeforeMutating(t *testing.T) {
	for _, page := range [][]byte{
		webIdentityResponse("PHID-USER-other"),
		[]byte(`<input name="__csrf__" value="B@csrf123"><a href="/logout/">Log out</a>`),
		[]byte(`<input name="__csrf__" value="B@csrf123"><data data-javelin-init-kind="behaviors" data-javelin-init-data="invalid"></data>`),
	} {
		for _, reply := range []bool{false, true} {
			service, transport := serviceWith(authorIdentityResponse(), revisionStatusResponse("needs-revision"), page)
			var err error
			if reply {
				_, err = service.replyWithStatus("D1", "20", "reply", false, true, "request-review")
			} else {
				_, err = service.submitWithStatus("D1", "request-review")
			}
			if err == nil {
				t.Fatal("combined action accepted unidentified or mismatched browser account")
			}
			for _, request := range transport.requests {
				if request.method == http.MethodPost && !strings.Contains(request.target, "/api/") {
					t.Fatal("web mutation occurred before identity validation")
				}
			}
			assertNoStatusEdit(t, transport.requests)
		}
	}
}

func TestWebViewerUsesOnlyTrustedInitializationFields(t *testing.T) {
	durable := []byte(`<data data-javelin-init-data="` + html.EscapeString(string(response(map[string]any{
		"durable-column": []any{map[string]any{
			"quicksandConfig": map[string]any{"subscriptions": []string{"PHID-USER-page-object", "PHID-USER-author"}},
		}},
	}))) + `" data-javelin-init-kind="behaviors"></data>`)
	phid, err := webViewerPHID(string(durable))
	if err != nil || phid != "PHID-USER-author" {
		t.Fatalf("durable viewer = %q, %v", phid, err)
	}
	for _, page := range []string{
		`<pre>"user":{"phid":"PHID-USER-author"}</pre>`,
		html.EscapeString(string(webIdentityResponse("PHID-USER-author"))),
		string(webIdentityResponse("PHID-USER-author")) + string(webIdentityResponse("PHID-USER-other")),
		string(webIdentityResponse("PHID-DREV-1")),
	} {
		if _, err := webViewerPHID(page); err == nil {
			t.Fatal("accepted untrusted or conflicting viewer metadata")
		}
	}
}

func TestCombinedSubmitPublishesThenChangesStatus(t *testing.T) {
	service, transport := serviceWith(
		authorIdentityResponse(), revisionStatusResponse("needs-revision"), webIdentityResponse("PHID-USER-author"),
		response(map[string]any{"payload": map[string]any{"redirect": "/D1"}}),
		revisionStatusResponse("needs-revision"), authorEditResponse(), revisionStatusResponse("needs-review"),
	)
	result, err := service.submitWithStatus("D1", "request-review")
	if err != nil || !result.Submitted || result.StatusAction == nil || !result.StatusAction.Verified {
		t.Fatalf("combined submit = %#v, %v", result, err)
	}
	if !strings.HasSuffix(transport.requests[3].target, "/comment/") ||
		transport.requests[3].form(t).Get("editengine.actions") != "[]" ||
		!strings.HasSuffix(transport.requests[5].target, "/api/differential.revision.edit") {
		t.Fatal("publication was not warning-safe and ordered before the status edit")
	}
}

func TestCombinedSubmitBlocksStatusOnPublicationDialog(t *testing.T) {
	service, transport := serviceWith(
		authorIdentityResponse(), revisionStatusResponse("needs-revision"), webIdentityResponse("PHID-USER-author"),
		response(map[string]any{"payload": map[string]any{"dialog": "Empty Comment"}}),
	)
	result, err := service.submitWithStatus("D1", "request-review")
	if err == nil || result.Submitted || result.Outcome != "rejected" || result.StatusAction == nil ||
		result.StatusAction.Attempted || result.StatusAction.Outcome != "not-attempted" {
		t.Fatalf("dialog submit = %#v, %v", result, err)
	}
	assertNoStatusEdit(t, transport.requests)
}

func TestCombinedSubmitReportsPartialStatusFailure(t *testing.T) {
	for _, test := range []struct {
		name        string
		responses   []any
		wantOutcome string
		accepted    bool
		unknown     bool
	}{
		{
			name: "state drift", responses: []any{revisionStatusResponse("accepted")}, wantOutcome: "blocked",
		},
		{
			name: "rejected", responses: []any{revisionStatusResponse("needs-revision"),
				response(map[string]any{"error_code": "ERR-INVALID-PARAMETER", "error_info": "unsupported action"})},
			wantOutcome: "rejected",
		},
		{
			name: "lost response", responses: []any{revisionStatusResponse("needs-revision"),
				errors.New("connection lost"), revisionStatusResponse("needs-review")},
			wantOutcome: "unknown", unknown: true,
		},
		{
			name: "generic Conduit exception", responses: []any{revisionStatusResponse("needs-revision"),
				response(map[string]any{"error_code": "ERR-CONDUIT-CORE", "error_info": "server exception"}),
				revisionStatusResponse("needs-review")},
			wantOutcome: "unknown", unknown: true,
		},
		{
			name: "unknown and observation failed", responses: []any{revisionStatusResponse("needs-revision"),
				errors.New("connection lost"), errors.New("observation unavailable")},
			wantOutcome: "unknown", unknown: true,
		},
		{
			name: "malformed response", responses: []any{revisionStatusResponse("needs-revision"),
				conduitResult(map[string]any{}), revisionStatusResponse("needs-review")},
			wantOutcome: "unknown", unknown: true,
		},
		{
			name: "readback failure", responses: []any{revisionStatusResponse("needs-revision"),
				authorEditResponse(), errors.New("read failed")},
			wantOutcome: "accepted-unverified", accepted: true,
		},
		{
			name: "readback mismatch", responses: []any{revisionStatusResponse("needs-revision"),
				authorEditResponse(), revisionStatusResponse("accepted")},
			wantOutcome: "accepted-unverified", accepted: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			responses := []any{authorIdentityResponse(), revisionStatusResponse("needs-revision"),
				webIdentityResponse("PHID-USER-author"), response(map[string]any{"payload": map[string]any{"redirect": "/D1"}})}
			responses = append(responses, test.responses...)
			service, transport := serviceWith(responses...)
			result, err := service.submitWithStatus("D1", "request-review")
			if err == nil || !result.Submitted || result.StatusAction == nil {
				t.Fatalf("partial status failure = %#v, %v", result, err)
			}
			status := result.StatusAction
			if status.Outcome != test.wantOutcome || status.Accepted != test.accepted ||
				status.OutcomeUnknown != test.unknown || status.Verified || status.Recovery == "" {
				t.Fatalf("status result = %#v", status)
			}
			if !strings.Contains(status.Recovery, "D1 verify --status needs-review --format json before considering a retry") ||
				!strings.Contains(status.Recovery, "If the expected status is already visible, do not repeat the action") {
				t.Fatalf("recovery did not prioritize read-only verification: %q", status.Recovery)
			}
			if test.name == "state drift" && !strings.Contains(err.Error(), "status needs-revision -> accepted") {
				t.Fatalf("drift error omitted the status transition: %v", err)
			}
			var partial *mutationResultError
			if !errors.As(err, &partial) {
				t.Fatal("partial result was not attached to the error")
			}
			encoded, marshalErr := json.Marshal(partial.commandResult())
			if marshalErr != nil || !strings.Contains(string(encoded), `"submitted":true`) ||
				!strings.Contains(string(encoded), `"outcome":"`+test.wantOutcome+`"`) {
				t.Fatalf("partial JSON = %s, %v", encoded, marshalErr)
			}
			text := ansi.Strip(renderSubmission(result))
			if !strings.Contains(text, "Submitted every pending draft") ||
				!strings.Contains(text, test.wantOutcome) || !strings.Contains(text, "do not rerun reply") {
				t.Fatalf("partial text = %q", text)
			}
			edits := 0
			for _, request := range transport.requests {
				if strings.HasSuffix(request.target, "/api/differential.revision.edit") {
					edits++
				}
			}
			if edits > 1 {
				t.Fatal("automatically retried uncertain status action")
			}
		})
	}
}

func TestAuthorActionBlocksAuthorDrift(t *testing.T) {
	changed := statusRevision("needs-revision")
	fields, _ := mapValue(changed["fields"])
	fields["authorPHID"] = "PHID-USER-other"
	service, transport := serviceWith(
		authorIdentityResponse(), revisionStatusResponse("needs-revision"),
		conduitResult(map[string]any{"data": []any{changed}}),
	)
	result, err := service.changeAuthorStatus("D1", "request-review")
	if err == nil || result.Attempted || result.Outcome != "blocked" || !strings.Contains(err.Error(), "changed after preflight") {
		t.Fatalf("author drift not rejected: %#v, %v", result, err)
	}
	assertNoStatusEdit(t, transport.requests)
}

func TestReplyStatusPreservesPublicationOnStatusFailure(t *testing.T) {
	service, _ := serviceWith(
		authorIdentityResponse(), revisionStatusResponse("needs-revision"), webIdentityResponse("PHID-USER-author"),
		conduitResult(map[string]any{"data": []any{transaction(1, "inline", 20, nil)}}),
		response(map[string]any{"payload": map[string]any{"inline": map[string]any{"id": 55}}}),
		response(map[string]any{"payload": map[string]any{"inline": map[string]any{"id": 55}}}),
		response(map[string]any{"payload": map[string]any{"redirect": "/D1"}}),
		revisionStatusResponse("needs-revision"),
		response(map[string]any{"error_code": "ERR-INVALID-PARAMETER", "error_info": "unsupported action"}),
	)
	result, err := service.replyWithStatus("D1", "20", "reply", false, true, "request-review")
	if err == nil || !result.Published || result.Draft || result.CreatedReplyID != 55 ||
		result.StatusAction == nil || result.StatusAction.Outcome != "rejected" {
		t.Fatalf("reply lost publication on status failure: %#v, %v", result, err)
	}
	var partial *mutationResultError
	if !errors.As(err, &partial) {
		t.Fatal("reply partial result was not attached to error")
	}
	encoded, marshalErr := json.Marshal(partial.commandResult())
	if marshalErr != nil || !strings.Contains(string(encoded), `"published":true`) ||
		!strings.Contains(string(encoded), `"created_reply_id":55`) || !strings.Contains(string(encoded), `"status_action"`) {
		t.Fatalf("reply partial JSON = %s, %v", encoded, marshalErr)
	}
	if text := ansi.Strip(renderInlineReply(result)); !strings.Contains(text, "Published inline reply #55") ||
		!strings.Contains(text, "rejected") {
		t.Fatalf("reply partial text = %q", text)
	}
}

func TestReplyStatusWaitsForCompleteTwoPhaseDone(t *testing.T) {
	for _, failure := range []string{"", "reply publication", "Done mutation", "Done publication", "Done verification"} {
		t.Run(failure, func(t *testing.T) {
			root := transaction(1, "inline", 20, map[string]any{"isDone": false})
			responses := []any{
				authorIdentityResponse(), revisionStatusResponse("needs-revision"), webIdentityResponse("PHID-USER-author"),
				conduitResult(map[string]any{"data": []any{root}}),
				response(map[string]any{"payload": map[string]any{"inline": map[string]any{"id": 55}}}),
				response(map[string]any{"payload": map[string]any{"inline": map[string]any{"id": 55}}}),
			}
			if failure == "reply publication" {
				responses = append(responses, response(map[string]any{"payload": map[string]any{"dialog": "warning"}}))
			} else {
				responses = append(responses, response(map[string]any{"payload": map[string]any{"redirect": "/D1"}}))
				if failure == "Done mutation" {
					responses = append(responses, errors.New("Done failed"))
				} else {
					responses = append(responses, response(map[string]any{"payload": map[string]any{"isChecked": true, "draftState": true}}))
					if failure == "Done publication" {
						responses = append(responses, response(map[string]any{"payload": map[string]any{"dialog": "warning"}}))
					} else {
						responses = append(responses, response(map[string]any{"payload": map[string]any{"redirect": "/D1"}}))
						if failure == "Done verification" {
							responses = append(responses, conduitResult(map[string]any{"data": []any{root}}))
						} else {
							fields, _ := mapValue(root["fields"])
							fields["isDone"] = true
							responses = append(responses, conduitResult(map[string]any{"data": []any{root}}),
								revisionStatusResponse("needs-revision"), authorEditResponse(), revisionStatusResponse("needs-review"))
						}
					}
				}
			}
			service, transport := serviceWith(responses...)
			result, err := service.replyWithStatus("D1", "20", "reply", true, true, "request-review")
			if result.StatusAction == nil {
				t.Fatal("missing status action result")
			}
			if failure != "" {
				if err == nil || result.StatusAction.Attempted {
					t.Fatalf("status ran after %s: %#v, %v", failure, result, err)
				}
				assertNoStatusEdit(t, transport.requests)
				return
			}
			if err != nil || !result.Published || !result.StatusAction.Verified {
				t.Fatalf("two-phase status = %#v, %v", result, err)
			}
			submits := submissionRequestIndexes(t, transport)
			if len(submits) != 2 {
				t.Fatalf("submissions = %v", submits)
			}
			last := transport.requests[len(transport.requests)-2]
			if !strings.HasSuffix(last.target, "/api/differential.revision.edit") ||
				submits[1] >= len(transport.requests)-2 {
				t.Fatal("status edit preceded final Done publication")
			}
		})
	}
}

func TestVerifyRevisionStatusAloneAndMixed(t *testing.T) {
	for _, expected := range []string{"needs-review", "needs-revision"} {
		for _, mixed := range []bool{false, true} {
			responses := []any{revisionStatusResponse("needs-review")}
			var replies []replyExpectation
			var done []string
			if mixed {
				root := transaction(1, "inline", 20, map[string]any{"isDone": true})
				reply := transaction(2, "inline", 55, map[string]any{"replyToCommentPHID": "PHID-CMT-20"})
				responses = append(responses, conduitResult(map[string]any{"data": []any{root, reply}}))
				replies = []replyExpectation{{ReplyID: 55, ParentID: 20}}
				done = []string{"20"}
			}
			service, transport := serviceWith(responses...)
			result, err := service.verifyWithStatus("D1", replies, done, expected)
			matches := expected == "needs-review"
			if err != nil || result.RevisionStatus == nil || result.ChecksPassed != matches ||
				result.RevisionStatus.Matches != matches || result.RevisionStatus.Observed != "needs-review" {
				t.Fatalf("status verification = %#v, %v", result, err)
			}
			if mixed && matches && (result.Status != "observed" || !result.DoneStateAmbiguous) {
				t.Fatal("status verification erased Done ambiguity")
			}
			if !mixed && len(transport.requests) != 1 {
				t.Fatal("status-only verification fetched comments or a diff")
			}
			if !matches && !strings.Contains(ansi.Strip(renderVerification(result)), "1 verification checks failed") {
				t.Fatal("status mismatch not counted in text output")
			}
		}
	}
}

func TestAuthorStatusCLIValidationAndHelp(t *testing.T) {
	for _, args := range [][]string{
		{"D1", "reply", "20", "--request-review"},
		{"D1", "submit", "--request-review", "--plan-changes"},
		{"D1", "reply", "20", "--submit", "--request-review", "--plan-changes"},
		{"D1", "verify", "--status", "Needs Review"},
		{"D1", "verify", "--status="},
	} {
		var stdout, stderr bytes.Buffer
		if Run(args, strings.NewReader("reply"), &stdout, &stderr) != 1 ||
			!strings.Contains(stderr.String(), "error:") {
			t.Fatalf("invalid args accepted: %v, %q", args, stderr.String())
		}
	}
	for _, args := range [][]string{
		{"D1", "--help"}, {"D1", "submit", "--help"}, {"D1", "reply", "--help"}, {"D1", "verify", "--help"},
	} {
		var stdout, stderr bytes.Buffer
		if Run(args, nil, &stdout, &stderr) != 0 {
			t.Fatalf("help failed: %v, %q", args, stderr.String())
		}
		want := "--request-review"
		if len(args) == 2 {
			want = "plan-changes"
		} else if args[1] == "verify" {
			want = "--status"
		}
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("help missing %s: %v", want, args)
		}
	}
}

func TestStatusCLIProducesStructuredPartialResults(t *testing.T) {
	isolateCredentialFiles(t)
	t.Setenv("PHAB_FEEDBACK_TOKEN", "test-token")
	t.Setenv("PHAB_FEEDBACK_SESSION_COOKIE", "test-cookie")
	t.Setenv("PHAB_FEEDBACK_ARCRC", filepath.Join(t.TempDir(), "missing"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/":
			_, _ = w.Write(webIdentityResponse("PHID-USER-author"))
		case "/api/user.whoami":
			_, _ = w.Write(authorIdentityResponse())
		case "/api/differential.revision.search":
			_, _ = w.Write(revisionStatusResponse("needs-revision"))
		case "/differential/revision/edit/1/comment/":
			_, _ = w.Write(response(map[string]any{"payload": map[string]any{"redirect": "/D1"}}))
		case "/api/differential.revision.edit":
			_, _ = w.Write(response(map[string]any{"error_code": "ERR-INVALID-PARAMETER", "error_info": "unsupported action"}))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("PHAB_FEEDBACK_HOST", server.URL)
	var stdout, stderr bytes.Buffer
	if Run([]string{"D1", "submit", "--request-review", "--format", "json"}, nil, &stdout, &stderr) != 1 {
		t.Fatal("partial failure exited successfully")
	}
	var result submissionResult
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("invalid JSON %q: %v", stdout.String(), err)
	}
	if !result.Submitted || result.StatusAction == nil || result.StatusAction.Outcome != "rejected" ||
		result.DoneVerificationNote == "" || !strings.Contains(stderr.String(), "publication succeeded") {
		t.Fatalf("CLI lost partial outcome: %#v, %q", result, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if Run([]string{"D1", "verify", "--status", "needs-review", "--format", "json"}, nil, &stdout, &stderr) != 1 {
		t.Fatal("status mismatch exited successfully")
	}
	var verified verificationResult
	if err := json.Unmarshal(stdout.Bytes(), &verified); err != nil || verified.ChecksPassed || verified.RevisionStatus == nil {
		t.Fatalf("CLI lost status mismatch: %q, %v", stdout.String(), err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("verification mismatch printed unexpected error: %q", stderr.String())
	}
}

func TestPlainSubmitStillNeedsNoToken(t *testing.T) {
	isolateCredentialFiles(t)
	t.Setenv("PHAB_FEEDBACK_TOKEN", "")
	t.Setenv("PHAB_FEEDBACK_SESSION_COOKIE", "test-cookie")
	t.Setenv("PHAB_FEEDBACK_ARCRC", filepath.Join(t.TempDir(), "missing"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			_, _ = io.WriteString(w, `<input name="__csrf__" value="B@csrf123">`)
		case "/differential/revision/edit/1/comment/":
			_, _ = w.Write(response(map[string]any{"payload": map[string]any{"redirect": "/D1"}}))
		default:
			t.Errorf("plain submit made unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("PHAB_FEEDBACK_HOST", server.URL)
	var stdout, stderr bytes.Buffer
	if Run([]string{"D1", "submit", "--format", "json"}, nil, &stdout, &stderr) != 0 {
		t.Fatalf("plain submit failed without token: %q", stderr.String())
	}
	if strings.Contains(stdout.String(), "status_action") {
		t.Fatalf("plain submit changed output: %q", stdout.String())
	}
}

package phabfeedback

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

type authorActionPreflight struct {
	RevisionID int
	PHID       string
	AuthorPHID string
	Status     string
	IsDraft    bool
}

func authorActionTarget(action string) (string, error) {
	switch action {
	case "request-review":
		return "needs-review", nil
	case "plan-changes":
		return "changes-planned", nil
	default:
		return "", fmt.Errorf("unsupported author status action %q", action)
	}
}

func knownRevisionStatus(status string) bool {
	return slices.Contains(fallbackStatusConstraints["open"], status) ||
		slices.Contains(fallbackStatusConstraints["closed"], status)
}

func (s *feedbackService) revisionStatusState(revisionID int) (authorActionPreflight, error) {
	var result searchPage
	if err := s.conduit.call("differential.revision.search", map[string]any{
		"constraints": map[string]any{"ids": []int{revisionID}},
	}, &result); err != nil {
		return authorActionPreflight{}, err
	}
	if len(result.Data) == 0 {
		return authorActionPreflight{}, fmt.Errorf("revision D%d was not found", revisionID)
	}
	if len(result.Data) != 1 {
		return authorActionPreflight{}, fmt.Errorf("revision search returned multiple records for D%d", revisionID)
	}
	record := result.Data[0]
	id, ok := intValue(record["id"])
	if !ok || id != revisionID {
		return authorActionPreflight{}, fmt.Errorf("revision search returned a different revision for D%d", revisionID)
	}
	fields, ok := record["fields"].(map[string]any)
	if !ok {
		return authorActionPreflight{}, fmt.Errorf("revision D%d returned invalid fields", revisionID)
	}
	status, ok := revisionStatusValue(fields["status"]).Value.(string)
	if !ok || !knownRevisionStatus(status) {
		return authorActionPreflight{}, fmt.Errorf("revision D%d returned an unsupported or missing status", revisionID)
	}
	phid, _ := record["phid"].(string)
	author, _ := fields["authorPHID"].(string)
	draft, draftOK := fields["isDraft"].(bool)
	if !strings.HasPrefix(phid, "PHID-DREV-") || !strings.HasPrefix(author, "PHID-USER-") || !draftOK {
		return authorActionPreflight{}, fmt.Errorf("revision D%d returned missing or invalid identity/draft fields", revisionID)
	}
	// Conduit's isDraft exports !shouldBroadcast, not the modern status's draft predicate.
	return authorActionPreflight{
		RevisionID: revisionID, PHID: phid, AuthorPHID: author, Status: status, IsDraft: draft,
	}, nil
}

func (s *feedbackService) prepareAuthorAction(revision, action string, combined bool) (authorActionResult, authorActionPreflight, error) {
	target, err := authorActionTarget(action)
	result := authorActionResult{Action: action, ExpectedStatus: target, Outcome: "blocked"}
	if err != nil {
		return result, authorActionPreflight{}, err
	}
	result.RevisionID, err = revisionNumber(revision)
	if err != nil {
		return result, authorActionPreflight{}, err
	}
	var identity struct {
		PHID string `json:"phid"`
	}
	if err := s.conduit.call("user.whoami", map[string]any{}, &identity); err != nil {
		return result, authorActionPreflight{}, err
	}
	if !strings.HasPrefix(identity.PHID, "PHID-USER-") {
		return result, authorActionPreflight{}, fmt.Errorf("user.whoami returned no valid user PHID")
	}
	state, err := s.revisionStatusState(result.RevisionID)
	if err != nil {
		return result, state, err
	}
	result.PriorStatus = state.Status
	if identity.PHID != state.AuthorPHID {
		return result, state, fmt.Errorf("only the author of D%d may %s", result.RevisionID, action)
	}
	if state.Status == target {
		return result, state, fmt.Errorf("revision D%d is already %s; %s would have no effect", result.RevisionID, target, action)
	}
	if !slices.Contains(fallbackStatusConstraints["open"], state.Status) {
		return result, state, fmt.Errorf("cannot %s closed revision D%d (%s)", action, result.RevisionID, state.Status)
	}
	if combined {
		if err := s.web.requireViewer(identity.PHID); err != nil {
			return result, state, err
		}
	}
	result.Outcome = "not-attempted"
	return result, state, nil
}

func (s *feedbackService) applyAuthorAction(result authorActionResult, before authorActionPreflight) (authorActionResult, error) {
	result.Recovery = fmt.Sprintf(
		"Inspect D%d and run D%d verify --status %s --format json before considering a retry. If the expected status is already visible, do not repeat the action. Otherwise, obtain fresh approval for the standalone %s action only; do not rerun reply, Done, or publication.",
		result.RevisionID, result.RevisionID, result.ExpectedStatus, result.Action,
	)
	current, err := s.revisionStatusState(result.RevisionID)
	if err != nil {
		result.Outcome = "blocked"
		return result, err
	}
	result.ObservedStatus = current.Status
	if current != before {
		result.Outcome = "blocked"
		return result, fmt.Errorf(
			"revision D%d author or status changed after preflight (status %s -> %s, draft %t -> %t); status action was not attempted",
			result.RevisionID, before.Status, current.Status, before.IsDraft, current.IsDraft,
		)
	}
	result.Attempted = true
	result.Outcome = "unknown"
	result.ObservedStatus = ""
	var edited struct {
		Object struct {
			ID   int    `json:"id"`
			PHID string `json:"phid"`
		} `json:"object"`
		Transactions []struct {
			PHID string `json:"phid"`
		} `json:"transactions"`
	}
	err = s.conduit.call("differential.revision.edit", map[string]any{
		"objectIdentifier": fmt.Sprintf("D%d", result.RevisionID),
		"transactions":     []map[string]any{{"type": result.Action, "value": true}},
	}, &edited)
	if err != nil {
		var rejected *conduitMethodError
		if errors.As(err, &rejected) && slices.Contains([]string{
			"ERR-INVALID-PARAMETER", "ERR-INVALID-AUTH", "ERR-PERMISSIONS",
		}, rejected.code) {
			result.Outcome = "rejected"
			return result, err
		}
		return s.observeUnknownAuthorAction(result, err)
	}
	confirmed := edited.Object.ID == result.RevisionID && edited.Object.PHID == before.PHID && len(edited.Transactions) > 0
	for _, transaction := range edited.Transactions {
		confirmed = confirmed && strings.HasPrefix(transaction.PHID, "PHID-XACT-")
	}
	if !confirmed {
		return s.observeUnknownAuthorAction(result, fmt.Errorf("author status edit returned no matching transaction confirmation"))
	}
	result.Accepted = true
	result.Outcome = "accepted-unverified"
	after, err := s.revisionStatusState(result.RevisionID)
	if err != nil {
		return result, fmt.Errorf("status transaction was accepted but its result could not be verified: %w", err)
	}
	result.ObservedStatus = after.Status
	if after.PHID != before.PHID || after.AuthorPHID != before.AuthorPHID || after.Status != result.ExpectedStatus {
		return result, fmt.Errorf("status transaction was accepted but D%d is not confirmed %s (observed %s)",
			result.RevisionID, result.ExpectedStatus, after.Status)
	}
	result.Outcome = "verified"
	result.Verified = true
	result.Recovery = ""
	return result, nil
}

func (s *feedbackService) observeUnknownAuthorAction(result authorActionResult, cause error) (authorActionResult, error) {
	result.OutcomeUnknown = true
	state, err := s.revisionStatusState(result.RevisionID)
	if err != nil {
		return result, fmt.Errorf("status mutation outcome is unknown: %w; status observation also failed: %w", cause, err)
	}
	result.ObservedStatus = state.Status
	return result, fmt.Errorf("status mutation outcome is unknown: %w; observed %s does not confirm this transaction", cause, state.Status)
}

func (s *feedbackService) changeAuthorStatus(revision, action string) (authorActionResult, error) {
	result, before, err := s.prepareAuthorAction(revision, action, false)
	if err == nil {
		result, err = s.applyAuthorAction(result, before)
	}
	if err != nil {
		return result, &mutationResultError{result: result, err: err}
	}
	return result, nil
}

func (s *feedbackService) submitWithStatus(revision, action string) (submissionResult, error) {
	if action == "" {
		return s.submit(revision)
	}
	status, before, err := s.prepareAuthorAction(revision, action, true)
	result := *unattemptedSubmission(status.RevisionID, "Author status preflight did not complete.")
	result.StatusAction = &status
	if err != nil {
		return result, &mutationResultError{result: result, err: err}
	}
	result, err = s.submit(revision)
	result.StatusAction = &status
	if err != nil {
		status.Recovery = "Publication did not complete successfully. Inspect pending drafts before approving any retry; the status action was not attempted."
		return result, &mutationResultError{result: result, err: err}
	}
	if !result.Submitted {
		return result, &mutationResultError{result: result, err: fmt.Errorf("publication was not confirmed; status action was not attempted")}
	}
	status, err = s.applyAuthorAction(status, before)
	if err != nil {
		return result, &mutationResultError{result: result, err: fmt.Errorf("publication succeeded but author status action failed: %w", err)}
	}
	return result, nil
}

func (s *feedbackService) replyWithStatus(revision, parent, message string, done, submit bool, action string) (inlineReplyResult, error) {
	if action == "" {
		return s.reply(revision, parent, message, done, submit)
	}
	if !submit {
		return inlineReplyResult{}, fmt.Errorf("author status flags on reply require --submit")
	}
	parentID, err := commentID(parent)
	if err != nil {
		return inlineReplyResult{}, err
	}
	status, before, err := s.prepareAuthorAction(revision, action, true)
	result := inlineReplyResult{RevisionID: status.RevisionID, Action: "reply", ParentCommentID: parentID, StatusAction: &status}
	if err != nil {
		return result, &mutationResultError{result: result, err: err}
	}
	result, err = s.reply(revision, parent, message, done, submit)
	result.RevisionID = status.RevisionID
	result.ParentCommentID = parentID
	if result.Action == "" {
		result.Action = "reply"
	}
	result.StatusAction = &status
	if err != nil {
		status.Recovery = "The reply/publication/Done workflow did not complete. Inspect its results before approving any retry; the status action was not attempted."
		return result, &mutationResultError{result: result, err: err}
	}
	if !result.Published {
		return result, &mutationResultError{result: result, err: fmt.Errorf("reply publication was not confirmed; status action was not attempted")}
	}
	status, err = s.applyAuthorAction(status, before)
	if err != nil {
		return result, &mutationResultError{result: result, err: fmt.Errorf("reply publication succeeded but author status action failed: %w", err)}
	}
	return result, nil
}

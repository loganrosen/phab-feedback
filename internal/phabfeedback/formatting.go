package phabfeedback

import (
	"fmt"
	"strings"
	"unicode"

	"charm.land/lipgloss/v2"
)

var (
	headerStyle  = lipgloss.NewStyle().Bold(true)
	idStyle      = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.BrightBlue)
	titleStyle   = lipgloss.NewStyle().Bold(true)
	labelStyle   = lipgloss.NewStyle().Foreground(lipgloss.BrightBlack)
	detailStyle  = lipgloss.NewStyle().Foreground(lipgloss.BrightBlack)
	linkStyle    = lipgloss.NewStyle().Foreground(lipgloss.BrightBlue).Underline(true)
	successStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.BrightGreen)
	errorStyle   = lipgloss.NewStyle().Foreground(lipgloss.BrightRed)
)

func renderText(command string, result any) (string, error) {
	switch command {
	case "list":
		value, err := typedResult[revisionListResult](result, command)
		return revisionList(value), err
	case "list-hosts":
		value, err := typedResult[multiHostListResult](result, command)
		return multiHostRevisionList(value), err
	case "overview":
		value, err := typedResult[overviewResult](result, command)
		return renderOverview(value), err
	case "threads":
		value, err := typedResult[threadsResult](result, command)
		return renderThreads(value), err
	case "timeline":
		value, err := typedResult[timelineResult](result, command)
		return renderTimeline(value), err
	case "comment":
		value, err := typedResult[commentResult](result, command)
		if err != nil {
			return "", err
		}
		return successStyle.Render(fmt.Sprintf("Posted a comment on D%d.", value.RevisionID)), nil
	case "reply":
		value, err := typedResult[inlineReplyResult](result, command)
		return renderInlineReply(value), err
	case "remove-comment":
		value, err := typedResult[removedCommentResult](result, command)
		if err != nil {
			return "", err
		}
		return successStyle.Render(fmt.Sprintf("Removed comment #%d from D%d.", value.CommentID, value.RevisionID)), nil
	case "done":
		value, err := typedResult[commentActionResult](result, command)
		return renderDone(value), err
	case "submit":
		value, err := typedResult[submissionResult](result, command)
		if err != nil {
			return "", err
		}
		return renderSubmission(value), nil
	case "request-review", "plan-changes":
		value, err := typedResult[authorActionResult](result, command)
		return renderAuthorAction(value), err
	case "rate-helpful":
		value, err := typedResult[commentActionResult](result, command)
		return renderCommentAction(value, "Rated", "helpful"), err
	case "rate-unhelpful":
		value, err := typedResult[commentActionResult](result, command)
		return renderCommentAction(value, "Rated", "unhelpful"), err
	case "ai-review":
		value, err := typedResult[aiReviewResult](result, command)
		return renderAIReview(value), err
	case "doctor":
		value, err := typedResult[doctorResult](result, command)
		return renderDoctor(value), err
	case "batch":
		value, err := typedResult[batchResult](result, command)
		return renderBatch(value), err
	case "verify":
		value, err := typedResult[verificationResult](result, command)
		return renderVerification(value), err
	default:
		return "", fmt.Errorf("text output is not supported for %s", command)
	}
}

func typedResult[T any](result any, command string) (T, error) {
	value, ok := result.(T)
	if !ok {
		var zero T
		return zero, fmt.Errorf("%s returned invalid result data", command)
	}
	return value, nil
}

func renderOverview(result overviewResult) string {
	return revisionSummaryText(result.Summary) + "\n\n" + renderThreads(result.Threads)
}

func renderInlineReply(result inlineReplyResult) string {
	replyID := result.CreatedReplyID
	if replyID == 0 {
		replyID = result.DraftCommentID
	}
	lines := make([]string, 0, 3)
	switch {
	case replyID == 0:
		lines = append(lines, decisionStyle("unresolved").Render(fmt.Sprintf(
			"Could not confirm reply creation for comment #%d on D%d.",
			result.ParentCommentID, result.RevisionID,
		)))
	case !result.Saved && !result.Draft && !result.Published:
		lines = append(lines, decisionStyle("unresolved").Render(fmt.Sprintf(
			"Created inline reply #%d to comment #%d on D%d, but did not confirm its saved state.",
			replyID, result.ParentCommentID, result.RevisionID,
		)))
	default:
		state := "Drafted"
		if result.Published {
			state = "Published"
		}
		lines = append(lines, successStyle.Render(fmt.Sprintf(
			"%s inline reply #%d to comment #%d on D%d.",
			state, replyID, result.ParentCommentID, result.RevisionID,
		)))
		if result.Done != nil {
			if result.Done.Recovery != "" {
				lines = append(lines, decisionStyle("unresolved").Render(fmt.Sprintf(
					"Done action for comment #%d requires recovery: %s",
					result.ParentCommentID, result.Done.Recovery,
				)))
			} else if !submissionHasDoneOutcome(result.Submission) {
				if boolPointerValue(result.Done.Draft) {
					lines = append(lines, successStyle.Render(fmt.Sprintf("Created a Done draft for comment #%d.", result.ParentCommentID)))
				} else {
					lines = append(lines, successStyle.Render(fmt.Sprintf("Confirmed comment #%d Done.", result.ParentCommentID)))
				}
			}
		}
	}
	switch {
	case result.ReplySubmission != nil && result.Submission != nil:
		lines = append(lines,
			detailStyle.Render("Reply submission:"), renderSubmission(*result.ReplySubmission),
			detailStyle.Render("Done submission:"), renderSubmission(*result.Submission),
		)
	case result.Submission != nil:
		lines = append(lines, renderSubmission(*result.Submission))
	case result.ReplySubmission != nil:
		lines = append(lines, renderSubmission(*result.ReplySubmission))
	}
	if result.StatusAction != nil {
		lines = append(lines, renderAuthorAction(*result.StatusAction))
	}
	return strings.Join(lines, "\n")
}

func renderAuthorAction(result authorActionResult) string {
	message := fmt.Sprintf("Status action %s on D%d: %s.", safe(result.Action), result.RevisionID, safe(result.Outcome))
	if result.Verified {
		message = fmt.Sprintf("Changed D%d from %s to %s (%s).",
			result.RevisionID, safe(result.PriorStatus), safe(result.ObservedStatus), safe(result.Action))
		message = successStyle.Render(message)
	} else {
		message = decisionStyle("unresolved").Render(message)
		if result.Accepted {
			message += "\n" + detailStyle.Render("The status transaction was accepted, but the resulting status was not verified.")
		}
	}
	if result.Recovery != "" {
		message += "\n" + detailStyle.Render("Recovery: "+safe(result.Recovery))
	}
	return message
}

func renderDone(result commentActionResult) string {
	if len(result.Comments) == 0 {
		return decisionStyle("unresolved").Render(fmt.Sprintf("No Done changes were confirmed on D%d.", result.RevisionID))
	}
	drafted := make([]string, 0, len(result.Comments))
	published := make([]string, 0, len(result.Comments))
	confirmed := make([]string, 0, len(result.Comments))
	recovery := make([]string, 0)
	doneVerificationPending := submissionHasDoneOutcome(result.Submission)
	for _, comment := range result.Comments {
		if comment.Recovery != "" {
			recovery = append(recovery, decisionStyle("unresolved").Render(fmt.Sprintf(
				"Done action for comment #%d on D%d requires recovery: %s",
				comment.CommentID, result.RevisionID, comment.Recovery,
			)))
			continue
		}
		if doneVerificationPending {
			continue
		}
		identifier := fmt.Sprintf("#%d", comment.CommentID)
		switch {
		case boolPointerValue(comment.Draft):
			drafted = append(drafted, identifier)
		case boolPointerValue(comment.Published):
			published = append(published, identifier)
		default:
			confirmed = append(confirmed, identifier)
		}
	}
	lines := make([]string, 0, 4)
	if len(drafted) > 0 {
		lines = append(lines, successStyle.Render(fmt.Sprintf(
			"Created Done drafts for %s on D%d.", strings.Join(drafted, ", "), result.RevisionID,
		)))
	}
	if len(published) > 0 {
		message := fmt.Sprintf("Confirmed %s already Done on D%d.", strings.Join(published, ", "), result.RevisionID)
		if result.Submission != nil && result.Submission.Submitted {
			message = fmt.Sprintf("Confirmed %s Done on D%d.", strings.Join(published, ", "), result.RevisionID)
		}
		lines = append(lines, successStyle.Render(message))
	}
	if len(confirmed) > 0 {
		lines = append(lines, successStyle.Render(fmt.Sprintf(
			"Confirmed %s Done on D%d.", strings.Join(confirmed, ", "), result.RevisionID,
		)))
	}
	if result.Submission != nil {
		lines = append(lines, renderSubmission(*result.Submission))
	}
	lines = append(lines, recovery...)
	if len(result.NotAttempted) > 0 {
		ids := make([]string, 0, len(result.NotAttempted))
		for _, identifier := range result.NotAttempted {
			ids = append(ids, fmt.Sprintf("#%d", identifier))
		}
		lines = append(lines, detailStyle.Render("Not attempted: "+strings.Join(ids, ", ")+"."))
	}
	return strings.Join(lines, "\n")
}

func renderCommentAction(result commentActionResult, verb, outcome string) string {
	ids := make([]string, 0, len(result.Comments))
	for _, comment := range result.Comments {
		ids = append(ids, fmt.Sprintf("#%d", comment.CommentID))
	}
	return successStyle.Render(fmt.Sprintf("%s %s %s on D%d.", verb, strings.Join(ids, ", "), outcome, result.RevisionID))
}

func renderSubmission(result submissionResult) string {
	text := renderSubmissionDetails(result)
	if result.StatusAction != nil {
		text += "\n" + renderAuthorAction(*result.StatusAction)
	}
	return text
}

func renderSubmissionDetails(result submissionResult) string {
	if result.Submitted {
		message := fmt.Sprintf("Submitted every pending draft you own on D%d.", result.RevisionID)
		if result.DoneVerification != nil || result.DoneVerificationNote != "" {
			message = fmt.Sprintf("Phabricator accepted the submission request on D%d.", result.RevisionID)
		}
		lines := []string{successStyle.Render(message)}
		if result.DoneVerification != nil {
			if result.DoneVerification.ChecksPassed {
				ids := make([]string, 0, len(result.DoneVerification.Done))
				for _, done := range result.DoneVerification.Done {
					ids = append(ids, fmt.Sprintf("#%d", done.CommentID))
				}
				lines = append(lines, decisionStyle("unresolved").Render(fmt.Sprintf(
					"Done state observed for %s on D%d, but Conduit cannot confirm it is published rather than a pending undo-Done draft.",
					strings.Join(ids, ", "), result.RevisionID,
				)))
			} else {
				unresolved := make([]string, 0, len(result.DoneVerification.Done))
				for _, done := range result.DoneVerification.Done {
					if !done.Found || !done.ConduitIsDone {
						unresolved = append(unresolved, fmt.Sprintf("#%d", done.CommentID))
					}
				}

				lines = append(lines, decisionStyle("unresolved").Render(fmt.Sprintf(
					"Done state is not visible for %s on D%d.",
					strings.Join(unresolved, ", "), result.RevisionID,
				)))
			}
		} else if result.DoneVerificationNote != "" {
			lines = append(lines, decisionStyle("unresolved").Render(fmt.Sprintf(
				"Done outcome unconfirmed on D%d: %s",
				result.RevisionID, result.DoneVerificationNote,
			)))
		}
		if result.Recovery != "" {
			lines = append(lines, detailStyle.Render("Recovery: "+result.Recovery))
		}
		return strings.Join(lines, "\n")
	}
	switch result.Outcome {
	case submissionOutcomeNotAttempted:
		return detailStyle.Render(fmt.Sprintf(
			"Submission was not attempted on D%d: %s", result.RevisionID, result.Recovery,
		))
	case submissionOutcomeBlocked:
		return decisionStyle("unresolved").Render(fmt.Sprintf(
			"Submission was blocked before it was attempted on D%d: %s", result.RevisionID, result.Recovery,
		))
	case submissionOutcomeRejected:
		detail := result.Dialog
		if detail == "" {
			detail = result.Recovery
		}
		return decisionStyle("unresolved").Render(fmt.Sprintf(
			"Submission was rejected on D%d: %s", result.RevisionID, detail,
		))
	default:
		if result.Recovery == "" {
			return decisionStyle("unresolved").Render(fmt.Sprintf(
				"Submission outcome is unknown on D%d.", result.RevisionID,
			))
		}
		return decisionStyle("unresolved").Render(fmt.Sprintf(
			"Submission outcome is unknown on D%d: %s", result.RevisionID, result.Recovery,
		))
	}
}

func submissionHasDoneOutcome(submission *submissionResult) bool {
	return submission != nil &&
		(submission.DoneVerification != nil || submission.DoneVerificationNote != "")
}

func renderAIReview(result aiReviewResult) string {
	switch result.Status {
	case "requested":
		return successStyle.Render(fmt.Sprintf("Requested a Review Helper AI review on D%d.", result.RevisionID))
	case "already-in-progress":
		return detailStyle.Render(fmt.Sprintf("A Review Helper AI review is already in progress on D%d.", result.RevisionID))
	default:
		return successStyle.Render(fmt.Sprintf("Review Helper responded to the AI review request for D%d.", result.RevisionID))
	}
}

func revisionList(result revisionListResult) string {
	lines := []string{headerStyle.Render(fmt.Sprintf("%d revisions", result.Count)) + detailStyle.Render(fmt.Sprintf(" (%s, %s)", safe(result.Role), safe(result.Status)))}
	for index, revision := range result.Revisions {
		if index > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, fmt.Sprintf(
			"%s  %s  %s",
			idStyle.Render(fmt.Sprintf("D%v", revision.ID)),
			statusStyle(revision.Status).Render(statusText(revision.Status)),
			titleStyle.Render(safe(orDefault(revision.Title, "(untitled)"))),
		))
		reviewerText := make([]string, 0, len(revision.Reviewers))
		for _, reviewer := range revision.Reviewers {
			reviewerStatus := safe(orDefault(reviewer.Decision, "unknown"))
			reviewerText = append(reviewerText, fmt.Sprintf("%s %s", name(&reviewer.Handle), decisionStyle(reviewerStatus).Render(decisionText(reviewerStatus))))
		}
		if len(reviewerText) == 0 {
			reviewerText = []string{"none"}
		}
		lines = append(lines, fmt.Sprintf("  %s  %s", labelStyle.Render("Author   "), name(revision.Author)))
		lines = append(lines, fmt.Sprintf("  %s  %s", labelStyle.Render("Reviewers"), strings.Join(reviewerText, ", ")))
		if mergeStatus := renderMergeStatus(revision, false); mergeStatus != "" {
			lines = append(lines, fmt.Sprintf("  %s  %s", labelStyle.Render("Merge    "), mergeStatus))
		}
		if revision.Modified != nil {
			lines = append(lines, fmt.Sprintf("  %s  %s", labelStyle.Render("Updated  "), detailStyle.Render(safe(revision.Modified))))
		}
		if revision.URI != nil {
			lines = append(lines, fmt.Sprintf("  %s  %s", labelStyle.Render("URL      "), linkStyle.Render(safe(revision.URI))))
		}
	}
	if stringValue(result.Cursor["after"]) != "" {
		lines = append(lines, "", labelStyle.Render("Next cursor  ")+safe(result.Cursor["after"]))
	}
	return strings.Join(lines, "\n")
}

func multiHostRevisionList(result multiHostListResult) string {
	sections := make([]string, 0, len(result.Hosts))
	for _, entry := range result.Hosts {
		header := headerStyle.Render(safe(entry.Host))
		if entry.Error != "" || entry.Result == nil {
			sections = append(sections, header+"\n"+errorStyle.Render("error: "+safe(entry.Error)))
			continue
		}
		sections = append(sections, header+"\n"+revisionList(*entry.Result))
	}
	return strings.Join(sections, "\n\n")
}

func revisionSummaryText(result revisionSummary) string {
	revision := result.Revision
	feedback := result.Feedback
	reviewerText := make([]string, 0, len(revision.Reviewers))
	for _, reviewer := range revision.Reviewers {
		reviewerStatus := safe(orDefault(reviewer.Decision, "unknown"))
		reviewerText = append(reviewerText, fmt.Sprintf("%s %s", name(&reviewer.Handle), decisionStyle(reviewerStatus).Render(decisionText(reviewerStatus))))
	}
	if len(reviewerText) == 0 {
		reviewerText = []string{"none"}
	}
	lines := []string{
		fmt.Sprintf("%s  %s  %s", idStyle.Render(fmt.Sprintf("D%v", revision.ID)), statusStyle(revision.Status).Render(statusText(revision.Status)), titleStyle.Render(safe(orDefault(revision.Title, "(untitled)")))),
		fmt.Sprintf("%s  %s", labelStyle.Render("Author             "), name(revision.Author)),
		fmt.Sprintf("%s  %s", labelStyle.Render("Reviewers          "), strings.Join(reviewerText, ", ")),
		fmt.Sprintf("%s  %d unresolved, %d resolved, %d replies, %d general comments", labelStyle.Render("Feedback           "), feedback.UnresolvedThreads, feedback.ResolvedThreads, feedback.Replies, feedback.GeneralComments),
		fmt.Sprintf("%s  %d", labelStyle.Render("Older diff comments"), feedback.OlderDiffComments),
	}
	if mergeStatus := renderMergeStatus(revision, true); mergeStatus != "" {
		lines = append(lines, fmt.Sprintf("%s  %s", labelStyle.Render("Merge              "), mergeStatus))
	}
	if revision.URI != nil {
		lines = append(lines, fmt.Sprintf("%s  %s", labelStyle.Render("URL                "), linkStyle.Render(safe(revision.URI))))
	}
	return strings.Join(lines, "\n")
}

func renderThreads(result threadsResult) string {
	lines := []string{headerStyle.Render(fmt.Sprintf("D%d: %d %s threads", result.RevisionID, result.Count, safe(result.State)))}
	for index, item := range result.Threads {
		if index > 0 {
			lines = append(lines, "")
		}
		state := "unresolved"
		if item.Resolved {
			state = "resolved"
		}
		lines = append(lines, fmt.Sprintf("%s  %s  %s", decisionStyle(state).Render(state), idStyle.Render(fmt.Sprintf("#%v", item.Root.ID)), detailStyle.Render(location(item.Root))))
		lines = append(lines, "  "+safe(orDefault(item.Root.Content, "")))
		for _, reply := range item.Replies {
			lines = append(lines, fmt.Sprintf("  %s %s to %s: %s", labelStyle.Render("Reply"), idStyle.Render(fmt.Sprintf("#%v", reply.ID)), idStyle.Render(fmt.Sprintf("#%v", reply.ReplyToCommentID)), safe(orDefault(reply.Content, ""))))
		}
	}
	for _, orphan := range result.OrphanReplies {
		parent := orphan.ReplyToCommentID
		if parent == nil {
			parent = orphan.ReplyToCommentPHID
		}
		lines = append(lines, "", fmt.Sprintf("%s  %s -> %s", decisionStyle("orphan").Render("orphan reply"), idStyle.Render(fmt.Sprintf("#%v", orphan.ID)), safe(parent)))
		lines = append(lines, "  "+safe(orDefault(orphan.Content, "")))
	}
	return strings.Join(lines, "\n")
}

func renderTimeline(result timelineResult) string {
	lines := []string{headerStyle.Render(fmt.Sprintf("D%d: %d feedback events", result.RevisionID, len(result.Events)))}
	for _, event := range result.Events {
		if event.Kind == "mention" {
			author, object := "", ""
			if event.Author != nil {
				author = safe(orDefault(event.Author.Name, event.Author.PHID))
			}
			if event.Object != nil {
				object = safe(orDefault(event.Object.FullName, stringValue(orDefault(event.Object.Name, event.Object.PHID))))
				if uri := stringValue(event.Object.URI); uri != "" {
					object += "  " + safe(uri)
				}
			}
			action := "mentioned this in"
			if event.Operation == "remove" {
				action = "removed mention from"
			}
			lines = append(lines, fmt.Sprintf("%s  transaction #%v  %s  %s %s %s",
				decisionStyle("mention").Render("mention"), event.TransactionID, safe(event.Created), author, action, object))
			if content := stringValue(event.Content); content != "" {
				lines = append(lines, "  "+safe(content))
			}
			continue
		}
		locationText := ""
		if event.Kind == "inline" {
			locationText = "  " + detailStyle.Render(location(event))
		}
		kind := safe(event.Kind)
		lines = append(lines, fmt.Sprintf("%s  %s%s  %s", decisionStyle(kind).Render(kind), idStyle.Render(fmt.Sprintf("#%v", event.ID)), locationText, safe(orDefault(event.Content, ""))))
	}
	return strings.Join(lines, "\n")
}

func statusStyle(status revisionStatus) lipgloss.Style {
	value := strings.ToLower(stringValue(status.Value))
	if value == "" {
		value = strings.ToLower(stringValue(status.Name))
	}
	return decisionStyle(value)
}

func decisionStyle(value string) lipgloss.Style {
	style := lipgloss.NewStyle().Bold(true)
	switch strings.ToLower(value) {
	case "accepted", "approved", "closed", "published", "resolved", "helpful":
		return style.Foreground(lipgloss.BrightGreen)
	case "rejected", "abandoned", "needs revision", "needs-revision", "unresolved", "unhelpful":
		return style.Foreground(lipgloss.BrightRed)
	case "blocking", "orphan", "orphan reply":
		return style.Foreground(lipgloss.BrightMagenta)
	case "needs review", "needs-review", "open", "unknown", "recomputing":
		return style.Foreground(lipgloss.BrightYellow)
	case "clean":
		return style.Foreground(lipgloss.BrightGreen)
	case "conflict":
		return style.Foreground(lipgloss.BrightRed)
	default:
		return style.Foreground(lipgloss.BrightCyan)
	}
}

func decisionText(value string) string {
	if strings.EqualFold(value, "rejected") {
		return "requested changes"
	}
	return value
}

func renderMergeStatus(revision revisionRecord, includeClean bool) string {
	merge := revision.MergeConflictStatus
	if merge == nil {
		return ""
	}
	status := strings.ToLower(stringValue(merge.Status))
	if boolValue(merge.IsStale) {
		return decisionStyle("recomputing").Render("Recomputing")
	}
	if status == "clean" && !includeClean {
		return ""
	}

	var label string
	switch status {
	case "clean":
		label = decisionStyle("clean").Render("Merges cleanly")
	case "conflict":
		label = decisionStyle("conflict").Render("Merge conflict")
	default:
		label = decisionStyle("unknown").Render("Unknown")
	}
	if reason := stringValue(merge.Reason); reason != "" {
		label += detailStyle.Render(" - " + safe(reason))
	}
	return label
}

func statusText(status revisionStatus) string {
	if stringValue(status.Name) != "" {
		return safe(status.Name)
	}
	return safe(orDefault(status.Value, "unknown"))
}

func name(handle *handleInfo) string {
	if handle == nil {
		return "unknown"
	}
	for _, value := range []any{handle.FullName, handle.Name, handle.PHID} {
		if stringValue(value) != "" {
			return safe(value)
		}
	}
	return "unknown"
}

func location(comment feedbackEvent) string {
	path := safe(orDefault(comment.Path, "(unknown path)"))
	if comment.Line == nil {
		return path
	}
	return fmt.Sprintf("%s:%v", path, comment.Line)
}

func renderDoctor(result doctorResult) string {
	lines := []string{headerStyle.Render("Diagnostics for " + result.Host)}
	for _, check := range result.Checks {
		style := successStyle
		if check.Status == "warning" {
			style = decisionStyle("unknown")
		} else if check.Status != "ok" {
			style = decisionStyle("unresolved")
		}
		lines = append(lines, fmt.Sprintf("%s  %s", style.Render(check.Name), check.Message))
	}
	return strings.Join(lines, "\n")
}

func renderBatch(result batchResult) string {
	switch result.State {
	case "planned":
		submission := "without submission"
		if result.TwoPhase {
			submission = "with two revision-wide submissions: replies first, then Done states"
		} else if result.Submit {
			submission = "with one final revision-wide submission"
		}
		return fmt.Sprintf("Validated %d planned mutations on D%d %s.", len(result.Mutations), result.RevisionID, submission)
	case "published":
		if submissionHasDoneOutcome(result.Submission) {
			rendered := renderSubmission(*result.Submission)
			if result.TwoPhase {
				rendered = detailStyle.Render("Published replies before Done states to avoid a Phabricator bug that drops Done on a first reply.") + "\n" + rendered
			}
			return rendered
		}
		submissions := "one submission"
		if result.TwoPhase && result.Submission != nil {
			submissions = "two submissions"
		}
		return successStyle.Render(fmt.Sprintf(
			"Published %d batch mutations and every other pending draft you own on D%d with %s.",
			len(result.Mutations), result.RevisionID, submissions,
		))
	case "unchanged":
		reason := "the batch created no new drafts"
		if result.Submission != nil && result.Submission.Recovery != "" {
			reason = result.Submission.Recovery
		}
		return detailStyle.Render(fmt.Sprintf("Submission was not attempted on D%d: %s", result.RevisionID, reason))
	case "partial", "failed":
		if result.Failure == nil {
			return decisionStyle("unresolved").Render(fmt.Sprintf("Batch stopped after an unreported failure on D%d.", result.RevisionID))
		}
		var lines []string
		if result.Failure.Action == "submit" {
			lines = append(lines, decisionStyle("unresolved").Render(fmt.Sprintf(
				"Batch submission stopped after %d completed mutations on D%d.",
				result.Failure.CompletedMutations, result.RevisionID,
			)))
		} else {
			lines = append(lines, decisionStyle("unresolved").Render(fmt.Sprintf(
				"Batch stopped at manifest action %d, mutation %d (%s), after %d completed mutations on D%d.",
				result.Failure.ActionIndex, result.Failure.MutationIndex, result.Failure.Action,
				result.Failure.CompletedMutations, result.RevisionID,
			)))
		}
		if result.ReplySubmission != nil {
			lines = append(lines, detailStyle.Render("Reply submission:"), renderSubmission(*result.ReplySubmission))
		}
		if result.Submission != nil {
			if result.ReplySubmission != nil {
				lines = append(lines, detailStyle.Render("Done submission:"))
			}
			lines = append(lines, renderSubmission(*result.Submission))
		}
		if len(result.Failure.NotAttemptedDone) > 0 {
			lines = append(lines, detailStyle.Render(fmt.Sprintf(
				"Done was not attempted for %s.", commentIDList(result.Failure.NotAttemptedDone),
			)))
		}
		return strings.Join(lines, "\n")
	default:
		return successStyle.Render(fmt.Sprintf("Created %d batch mutation drafts on D%d.", len(result.Mutations), result.RevisionID))
	}
}

func renderVerification(result verificationResult) string {
	var summary string
	switch result.Status {
	case "verified":
		summary = successStyle.Render(fmt.Sprintf(
			"Verified %d reply links on D%d.", len(result.Replies), result.RevisionID,
		))
		if result.RevisionStatus != nil {
			summary = successStyle.Render(fmt.Sprintf("Verified revision status and %d reply links on D%d.", len(result.Replies), result.RevisionID))
		}
	case "observed":
		summary = decisionStyle("unknown").Render(fmt.Sprintf(
			"Observed %d reply links and %d ambiguous Conduit Done indicators on D%d.",
			len(result.Replies), len(result.Done), result.RevisionID,
		))
	default:
		failed := 0
		for _, reply := range result.Replies {
			if !reply.Found || !reply.Linked {
				failed++
			}
		}
		for _, done := range result.Done {
			if !done.Found || !done.ConduitIsDone {
				failed++
			}
		}
		if result.RevisionStatus != nil && !result.RevisionStatus.Matches {
			failed++
		}
		summary = decisionStyle("unresolved").Render(fmt.Sprintf("%d verification checks failed on D%d.", failed, result.RevisionID))
	}
	lines := []string{summary}
	if result.RevisionStatus != nil {
		lines = append(lines, detailStyle.Render(fmt.Sprintf("Revision status: expected %s, observed %s.",
			safe(result.RevisionStatus.Expected), safe(result.RevisionStatus.Observed))))
	}
	for _, limitation := range result.Limitations {
		lines = append(lines, detailStyle.Render("Limitation: "+limitation))
	}
	return strings.Join(lines, "\n")
}

func safe(value any) string {
	var result strings.Builder
	for _, character := range fmt.Sprint(value) {
		switch character {
		case '\n':
			result.WriteString(`\n`)
		case '\r':
			result.WriteString(`\r`)
		case '\t':
			result.WriteString(`\t`)
		default:
			if character < 32 || (character >= 127 && character <= 159) || unicode.Is(unicode.Cc, character) {
				fmt.Fprintf(&result, `\x%02x`, character)
			} else {
				result.WriteRune(character)
			}
		}
	}
	return result.String()
}

func orDefault(value any, fallback string) any {
	if value == nil || stringValue(value) == "" {
		return fallback
	}
	return value
}

func commentIDList(ids []int) string {
	labels := make([]string, 0, len(ids))
	for _, id := range ids {
		labels = append(labels, fmt.Sprintf("#%d", id))
	}
	return strings.Join(labels, ", ")
}

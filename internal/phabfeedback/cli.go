package phabfeedback

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/relvacode/iso8601"
	"github.com/spf13/cobra"
)

type appOptions struct {
	host, config, firefoxProfile string
	format                       string
	firefoxCookies               bool
	stdin                        io.Reader
	stdout, stderr               io.Writer
}

type messageOptions struct {
	message, messageFile       string
	messageSet, messageFileSet bool
}

type authorActionOptions struct {
	requestReview bool
	planChanges   bool
}

func (o authorActionOptions) action(submit bool) (string, error) {
	if o.requestReview && o.planChanges {
		return "", fmt.Errorf("--request-review and --plan-changes are mutually exclusive")
	}
	if (o.requestReview || o.planChanges) && !submit {
		return "", fmt.Errorf("author status flags on reply require --submit")
	}
	if o.requestReview {
		return "request-review", nil
	}
	if o.planChanges {
		return "plan-changes", nil
	}
	return "", nil
}

func addAuthorActionFlags(command *cobra.Command, options *authorActionOptions) {
	command.Flags().BoolVar(&options.requestReview, "request-review", false, "After successful publication, request review as the author; requires separate status-action approval")
	command.Flags().BoolVar(&options.planChanges, "plan-changes", false, "After successful publication, plan changes as the author; requires separate status-action approval")
}

type commandStatusError struct{}

func (*commandStatusError) Error() string { return "command reported failed checks" }

const (
	defaultListRole   = "responsible"
	defaultListStatus = "open"
	defaultListLimit  = 25
)

func Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	root := newRootCommand(args, stdin, stdout, stderr)
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		if _, ok := errors.AsType[*commandStatusError](err); !ok {
			_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
		}
		return 1
	}
	return 0
}

func newRootCommand(args []string, stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	options := &appOptions{stdin: stdin, stdout: stdout, stderr: stderr}
	root := &cobra.Command{
		Use:   "phab-feedback",
		Short: "Manage Phabricator and Phorge review feedback",
		Long:  "List review work, or pass a revision first to inspect and respond to it.\nUse D123 --help for revision commands, or skill show for the bundled agent workflow.",
		Example: strings.Join([]string{
			"  phab-feedback",
			"  phab-feedback list --role reviewing",
			"  phab-feedback D123",
			"  phab-feedback D123 --threads=all",
			"  phab-feedback D123 reply 456 --message-file reply.txt",
			"  phab-feedback batch actions.json --dry-run",
		}, "\n"),
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(command *cobra.Command, _ []string) error {
			return options.list(command.Context(), defaultListRole, defaultListStatus, nil, defaultListLimit, "")
		},
	}
	root.SetIn(stdin)
	root.SetOut(stdout)
	root.SetErr(stderr)
	root.PersistentFlags().StringVar(&options.host, "host", "", "Phabricator/Phorge base URL")
	root.PersistentFlags().StringVar(&options.config, "config", "", "Path to config JSON (default: XDG config directory)")
	root.PersistentFlags().BoolVar(&options.firefoxCookies, "firefox-cookies", false, "Report Firefox discovery failures directly (discovery is automatic)")
	root.PersistentFlags().StringVar(&options.firefoxProfile, "firefox-profile", "", "Restrict Firefox cookie discovery to this profile")
	root.PersistentFlags().StringVar(&options.format, "format", "text", "Output format: text or json")
	root.PersistentPreRunE = func(_ *cobra.Command, _ []string) error {
		return validateFormat(options.format)
	}
	root.AddCommand(newListCommand(options))
	root.AddCommand(newDoctorCommand(options))
	root.AddCommand(newBatchCommand(options))
	root.AddCommand(newSkillCommand(options))
	if revision := revisionArgument(root, args); revision != "" {
		root.AddCommand(newRevisionGroup(options, revision))
	}
	return root
}

func newDoctorCommand(app *appOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Diagnose configuration and credentials without making changes",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			result := app.doctor(command.Context())
			var outputErr error
			if app.format == "text" {
				text, err := renderText("doctor", result)
				if err != nil {
					return err
				}
				_, outputErr = lipgloss.Fprintln(app.stdout, text)
			} else {
				encoder := json.NewEncoder(app.stdout)
				encoder.SetIndent("", "  ")
				encoder.SetEscapeHTML(false)
				outputErr = encoder.Encode(result)
			}
			if outputErr != nil {
				return outputErr
			}
			if !result.OK {
				return &commandStatusError{}
			}
			return nil
		},
	}
}

func (app *appOptions) doctor(ctx context.Context) doctorResult {
	options := credentialOptions{
		host: app.host, configPath: app.config, firefoxProfile: app.firefoxProfile,
		firefoxCookies: app.firefoxCookies || app.firefoxProfile != "",
	}
	base, err := resolveCredentials(ctx, options)
	if err != nil {
		return doctorResult{
			Checks: []doctorCheck{{Name: "host", Status: "error", Message: err.Error()}},
			OK:     false,
		}
	}
	result := doctorResult{Host: base.host, OK: true}
	result.Checks = append(result.Checks, doctorCheck{Name: "host", Status: "ok", Message: "resolved " + base.host})
	client := httpTransport{client: defaultHTTPClient(base.host)}
	requests := transportFunc(func(
		method, target string,
		headers http.Header,
		data io.Reader,
	) (transportResponse, error) {
		return client.Request(ctx, method, target, headers, data)
	})

	tokenOptions := options
	tokenOptions.requireToken = true
	tokenCredentials, tokenErr := resolveCredentials(ctx, tokenOptions)
	if tokenErr != nil {
		result.OK = false
		result.Checks = append(result.Checks, doctorCheck{Name: "conduit", Status: "error", Message: tokenErr.Error()})
	} else {
		conduit := conduitClient{host: base.host, token: tokenCredentials.token, transport: requests}
		var identity struct {
			UserName string `json:"userName"`
			RealName string `json:"realName"`
		}
		if err := conduit.call("user.whoami", map[string]any{}, &identity); err != nil {
			result.OK = false
			result.Checks = append(result.Checks,
				doctorCheck{Name: "conduit", Status: "error", Message: err.Error()},
			)
		} else {
			name := identity.UserName
			if identity.RealName != "" {
				name = identity.RealName + " (" + identity.UserName + ")"
			}
			result.Checks = append(result.Checks,
				doctorCheck{Name: "conduit", Status: "ok", Message: "authenticated as " + name},
			)
		}
	}

	cookieOptions := options
	cookieOptions.requireCookie = true
	cookieCredentials, cookieErr := resolveCredentials(ctx, cookieOptions)
	if cookieErr != nil {
		result.Checks = append(result.Checks,
			doctorCheck{Name: "web session", Status: "warning", Message: cookieErr.Error() + "; browser-only commands are unavailable"},
			doctorCheck{Name: "Review Helper", Status: "warning", Message: "not checked without a web session"},
		)
		return result
	}
	web := webClient{host: base.host, cookie: cookieCredentials.cookie, transport: requests}
	if _, err := web.csrf(); err != nil {
		result.OK = false
		result.Checks = append(result.Checks,
			doctorCheck{Name: "web session", Status: "error", Message: err.Error()},
			doctorCheck{Name: "Review Helper", Status: "warning", Message: "not checked because the web session failed"},
		)
		return result
	}
	authenticated, loaded := web.sessionAuthenticated()
	if !loaded || !authenticated {
		result.OK = false
		result.Checks = append(result.Checks,
			doctorCheck{Name: "web session", Status: "error", Message: "the session cookie did not produce a logged-in Phabricator page"},
			doctorCheck{Name: "Review Helper", Status: "warning", Message: "not checked because the web session is not logged in"},
		)
		return result
	}
	result.Checks = append(result.Checks, doctorCheck{Name: "web session", Status: "ok", Message: "authenticated session and CSRF token are available"})
	hasReviewHelper, detected := web.hasReviewHelper()
	if detected && hasReviewHelper {
		result.Checks = append(result.Checks, doctorCheck{Name: "Review Helper", Status: "ok", Message: "best-effort detection found Review Helper on the host homepage"})
	} else {
		result.Checks = append(result.Checks, doctorCheck{Name: "Review Helper", Status: "warning", Message: "Review Helper was not referenced on the host homepage; availability is unknown"})
	}
	return result
}

func revisionArgument(root *cobra.Command, args []string) string {
	for index := 0; index < len(args); index++ {
		arg := args[index]
		if arg == "" {
			continue
		}
		if arg == "help" || arg == cobra.ShellCompRequestCmd || arg == cobra.ShellCompNoDescRequestCmd {
			continue
		}
		if value, ok := strings.CutPrefix(arg, "--"); ok {
			name, _, hasValue := strings.Cut(value, "=")
			flag := root.PersistentFlags().Lookup(name)
			if !hasValue && flag != nil && flag.NoOptDefVal == "" {
				index++
			}
			continue
		}
		if name, ok := strings.CutPrefix(arg, "-"); ok {
			flag := root.PersistentFlags().ShorthandLookup(name)
			if flag != nil && flag.NoOptDefVal == "" {
				index++
			}
			continue
		}
		for _, command := range root.Commands() {
			if arg == command.Name() {
				return ""
			}
		}
		if strings.HasPrefix(strings.ToLower(arg), "d") || arg[0] >= '0' && arg[0] <= '9' {
			return arg
		}
		return ""
	}
	return ""
}

func newRevisionGroup(app *appOptions, revision string) *cobra.Command {
	var threadState string
	var timeline, currentDiffOnly bool
	_, revisionErr := revisionNumber(revision)
	command := &cobra.Command{
		Use:   revision,
		Short: "Inspect and respond to " + strings.ToUpper(revision),
		Args: func(command *cobra.Command, args []string) error {
			if len(args) == 1 && command.Flags().Changed("threads") {
				return fmt.Errorf("unexpected argument %q; use --threads=%s", args[0], args[0])
			}
			return cobra.NoArgs(command, args)
		},
		PreRunE: func(command *cobra.Command, _ []string) error {
			if revisionErr != nil {
				return revisionErr
			}
			hasThreads := command.Flags().Changed("threads")
			if timeline && hasThreads {
				return fmt.Errorf("--timeline and --threads are mutually exclusive")
			}
			if hasThreads && !slices.Contains([]string{"unresolved", "resolved", "all"}, threadState) {
				return fmt.Errorf("invalid --threads value %q", threadState)
			}
			if currentDiffOnly && !hasThreads {
				return fmt.Errorf("--current-diff-only requires --threads")
			}
			return nil
		},
		RunE: func(command *cobra.Command, _ []string) error {
			if timeline {
				return app.execute(command.Context(), "timeline", true, false, func(service *feedbackService) (any, error) {
					return service.timeline(revision)
				})
			}
			if command.Flags().Changed("threads") {
				return app.execute(command.Context(), "threads", true, false, func(service *feedbackService) (any, error) {
					return service.threads(revision, threadState, currentDiffOnly)
				})
			}
			return app.execute(command.Context(), "overview", true, false, func(service *feedbackService) (any, error) {
				summary, err := service.show(revision)
				if err != nil {
					return nil, err
				}
				threads, err := service.threads(revision, "unresolved", false)
				if err != nil {
					return nil, err
				}
				return overviewResult{Summary: summary, Threads: threads}, nil
			})
		},
	}
	command.Flags().BoolVar(&timeline, "timeline", false, "Show the complete chronological feedback timeline")
	command.Flags().StringVar(&threadState, "threads", "", "Show threads: unresolved, resolved, or all")
	command.Flags().Lookup("threads").NoOptDefVal = "unresolved"
	command.Flags().BoolVar(&currentDiffOnly, "current-diff-only", false, "Only include threads rooted on the current diff")
	command.AddGroup(
		&cobra.Group{ID: "respond", Title: "Respond:"},
		&cobra.Group{ID: "mozilla", Title: "Mozilla Review Helper:"},
	)
	command.AddCommand(
		newCommentCommand(app, revision),
		newReplyCommand(app, revision),
		newRemoveCommentCommand(app, revision),
		newDoneCommand(app, revision),
		newSubmitCommand(app, revision),
		newAuthorActionCommand(app, revision, "request-review"),
		newAuthorActionCommand(app, revision, "plan-changes"),
		newVerifyCommand(app, revision),
		newRateCommand(app, revision),
		newAIReviewCommand(app, revision),
	)
	return command
}

func newListCommand(app *appOptions) *cobra.Command {
	var role, status, modifiedAfter, after string
	var limit int
	command := &cobra.Command{
		Use:   "list",
		Short: "List revisions for the authenticated user",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if limit < 1 {
				return fmt.Errorf("revision limit must be positive")
			}
			var modified *int64
			if modifiedAfter != "" {
				value, err := parseTime(modifiedAfter)
				if err != nil {
					return err
				}
				modified = &value
			}
			return app.list(command.Context(), role, status, modified, limit, after)
		},
	}
	command.Flags().StringVar(&role, "role", defaultListRole, "Relationship to listed revisions: responsible, authored, or reviewing")
	command.Flags().StringVar(&status, "status", defaultListStatus, "Revision status filter: open, closed, or all")
	command.Flags().StringVar(&modifiedAfter, "modified-after", "", "Only revisions updated after an ISO 8601 time or Unix timestamp")
	command.Flags().IntVar(&limit, "limit", defaultListLimit, "Maximum revisions to return")
	command.Flags().StringVar(&after, "after", "", "Continue from a cursor returned by an earlier list command")
	command.PreRunE = func(_ *cobra.Command, _ []string) error {
		if !slices.Contains([]string{"responsible", "authored", "reviewing"}, role) {
			return fmt.Errorf("invalid --role value %q", role)
		}
		if !slices.Contains([]string{"open", "closed", "all"}, status) {
			return fmt.Errorf("invalid --status value %q", status)
		}
		return nil
	}
	return command
}

func newCommentCommand(app *appOptions, revision string) *cobra.Command {
	message := messageOptions{}
	command := &cobra.Command{
		Use:     "comment",
		Short:   "Post an immediate top-level revision comment",
		GroupID: "respond",
		Args:    cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			text, err := readMessage(message, app.stdin)
			if err != nil {
				return err
			}
			return app.execute(command.Context(), "comment", true, false, func(service *feedbackService) (any, error) {
				return service.postComment(revision, text)
			})
		},
	}
	addMessageFlags(command, &message)
	return command
}

func newReplyCommand(app *appOptions, revision string) *cobra.Command {
	message := messageOptions{}
	var done, submit bool
	status := authorActionOptions{}
	command := &cobra.Command{
		Use:   "reply COMMENT_ID",
		Short: "Draft a true reply to an inline comment",
		Long: "Create an inline reply draft using the exact comment id from --threads or --timeline.\n" +
			"Obtain separate approval for reply text, optional Done, and publication.\n" +
			"Without --submit nothing is published. --submit publishes all eligible pending\n" +
			"drafts you own on this revision, including unrelated browser drafts. Every server\n" +
			"dialog blocks publication; warnings are never overridden. With --done, the parent\n" +
			"Done state is checked after submission; Conduit's positive state remains ambiguous.\n" +
			"If this is the parent's first reply, --done requires --submit and publishes in two\n" +
			"submissions, reply first, because Phabricator drops Done published with a first reply.\n" +
			"Author status flags require --submit and matching browser/token accounts. The status\n" +
			"action runs only after the complete workflow succeeds, with separate approval;\n" +
			"publication and status notifications may be separate. Never blindly retry partial success.",
		GroupID: "respond",
		Args:    cobra.ExactArgs(1),
		PreRunE: func(_ *cobra.Command, _ []string) error {
			_, err := status.action(submit)
			return err
		},
		RunE: func(command *cobra.Command, args []string) error {
			action, err := status.action(submit)
			if err != nil {
				return err
			}
			text, err := readMessage(message, app.stdin)
			if err != nil {
				return err
			}
			return app.execute(command.Context(), "reply", true, true, func(service *feedbackService) (any, error) {
				return service.replyWithStatus(revision, args[0], text, done, submit, action)
			})
		},
	}
	addMessageFlags(command, &message)
	command.Flags().BoolVar(&done, "done", false, "Also mark the parent comment Done after drafting the reply")
	command.Flags().BoolVar(&submit, "submit", false, "Publish every pending draft you own on this revision, including unrelated drafts; never override warnings")
	addAuthorActionFlags(command, &status)
	return command
}

func newRemoveCommentCommand(app *appOptions, revision string) *cobra.Command {
	return &cobra.Command{
		Use:   "remove-comment COMMENT_ID",
		Short: "Remove an accidental top-level comment",
		Long: "Immediately remove an accidental top-level comment after validating its type.\n" +
			"Use the exact comment id from the timeline and obtain approval for removal;\n" +
			"this is not a draft action and cannot remove inline comments.",
		GroupID: "respond",
		Args:    cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			return app.execute(command.Context(), "remove-comment", true, true, func(service *feedbackService) (any, error) {
				return service.removeComment(revision, args[0])
			})
		},
	}
}

func newDoneCommand(app *appOptions, revision string) *cobra.Command {
	var submit bool
	command := &cobra.Command{
		Use:   "done COMMENT_ID...",
		Short: "Mark inline comments Done as drafts",
		Long: "Create Done drafts using exact comment ids from --threads or --timeline.\n" +
			"Draft creation and publication require separate approval. --submit publishes\n" +
			"all eligible pending drafts you own, including unrelated drafts, unless every\n" +
			"target was already published Done and no new draft was created.\n" +
			"After submission, Done targets are checked again; Conduit's positive state remains\n" +
			"ambiguous between published Done and a pending undo-Done draft.\n" +
			"If interrupted, inspect the comment and rerun done before any later submission:\n" +
			"an upstream toggle may have left a pending undo-Done draft.",
		GroupID: "respond",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			return app.execute(command.Context(), "done", true, true, func(service *feedbackService) (any, error) {
				return service.markDone(revision, args, submit)
			})
		},
	}
	command.Flags().BoolVar(&submit, "submit", false, "After creating a Done draft, publish every pending draft you own on this revision; never override warnings")
	return command
}

func newSubmitCommand(app *appOptions, revision string) *cobra.Command {
	status := authorActionOptions{}
	command := &cobra.Command{
		Use:     "submit",
		Short:   "Publish every pending draft you own on this revision; never override warnings",
		GroupID: "respond",
		Args:    cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			action, err := status.action(true)
			if err != nil {
				return err
			}
			return app.execute(command.Context(), "submit", action != "", true, func(service *feedbackService) (any, error) {
				result, err := service.submitWithStatus(revision, action)
				if result.Submitted {
					result.DoneVerificationNote = "No target comment IDs were supplied; target-specific Done state was not verified."
				}
				if err != nil {
					return result, &mutationResultError{result: result, err: err}
				}
				return result, nil
			})
		},
	}
	command.Long = "Publish every pending draft you own that is eligible on this revision, including\n" +
		"unrelated drafts created earlier in the browser or by another command. Inspect\n" +
		"pending drafts and obtain publication approval separately from draft creation.\n" +
		"Every server dialog, including Empty Comment and Action(s) With No Effect,\n" +
		"blocks publication. Save or close any active inline editor, re-inspect drafts,\n" +
		"and approve a retry; never override warnings. Submission acceptance does not\n" +
		"verify specific Done targets; use done --submit or verify --done COMMENT_ID.\n" +
		"Author status flags require matching browser/token accounts and separate approval.\n" +
		"Publication runs first, then Conduit changes status; notifications may be separate.\n" +
		"Any dialog blocks the status action. With no drafts, use the standalone action.\n" +
		"On partial success, inspect and retry only the unfinished operation."
	addAuthorActionFlags(command, &status)
	return command
}

func newAuthorActionCommand(app *appOptions, revision, action string) *cobra.Command {
	command := newContextActionCommand(app, revision, action, "Immediately change revision status as its author", true, false, func(service *feedbackService, revision string) (any, error) {
		return service.changeAuthorStatus(revision, action)
	})
	command.GroupID = "respond"
	command.Long = "Immediately apply " + action + " through Conduit, without publishing pending drafts.\n" +
		"Obtain approval for this exact status action separately from replies or publication.\n" +
		"The authenticated user must be the author and the transition must have an effect.\n" +
		"The resulting status is read back; uncertain outcomes are never automatically retried."
	return command
}

func newVerifyCommand(app *appOptions, revision string) *cobra.Command {
	var replyValues, doneValues []string
	var expectedStatus string
	command := &cobra.Command{
		Use:   "verify",
		Short: "Verify revision status, reply linkage, and visible Conduit Done states",
		Long: "Check visible reply ids and direct-parent linkage, not independent publication proof.\n" +
			"Conduit isDone=true represents both published Done and pending undo-Done.\n" +
			"An observed Done result is a visible-state check, not definitive publication proof.\n" +
			"--status checks the revision's modern status value and can be used alone.",
		GroupID: "respond",
		Args:    cobra.NoArgs,
		PreRunE: func(command *cobra.Command, _ []string) error {
			if command.Flags().Changed("status") && !knownRevisionStatus(expectedStatus) {
				return fmt.Errorf("unsupported --status value %q", expectedStatus)
			}
			return nil
		},
		RunE: func(command *cobra.Command, _ []string) error {
			replies, err := parseReplyExpectations(replyValues)
			if err != nil {
				return err
			}
			return app.execute(command.Context(), "verify", true, false, func(service *feedbackService) (any, error) {
				result, err := service.verifyWithStatus(revision, replies, doneValues, expectedStatus)
				if err != nil {
					return result, err
				}
				if !result.ChecksPassed {
					return result, &mutationResultError{result: result, err: &commandStatusError{}}
				}
				return result, nil
			})
		},
	}
	command.Flags().StringArrayVar(&replyValues, "reply", nil, "Expected reply linkage as REPLY_ID:PARENT_ID (repeatable)")
	command.Flags().StringArrayVar(&doneValues, "done", nil, "Expected Conduit isDone comment ID (repeatable)")
	command.Flags().StringVar(&expectedStatus, "status", "", "Expected revision status: needs-review, needs-revision, changes-planned, accepted, draft, published, or abandoned")
	return command
}

func newBatchCommand(app *appOptions) *cobra.Command {
	var dryRun, submit bool
	command := &cobra.Command{
		Use:   "batch MANIFEST",
		Short: "Validate and execute ordered reply and Done actions from JSON",
		Long: "Validate every manifest action and target before creating reply and Done drafts\n" +
			"in order. --dry-run makes no mutations. Draft creation and publication require\n" +
			"separate approval. --submit publishes all eligible pending drafts you own on the\n" +
			"revision, including drafts outside the manifest. It submits once, or twice when a\n" +
			"comment gets its first reply and Done: replies first, then Done states, because\n" +
			"Phabricator drops Done published with a first reply. Without --submit, that\n" +
			"combination is rejected before any mutation.\n" +
			"Remote partial failures may leave earlier drafts; inspect recovery and exit status\n" +
			"before retrying. No submission follows a failed draft operation. Server dialogs\n" +
			"block publication and are never overridden. All-already-Done batches with no new\n" +
			"draft skip submission rather than publishing unrelated drafts.",
		Args: cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			manifest, err := readBatchManifest(args[0])
			if err != nil {
				return err
			}
			return app.execute(command.Context(), "batch", true, !dryRun, func(service *feedbackService) (any, error) {
				return service.batch(manifest, submit, dryRun)
			})
		},
	}
	command.Flags().BoolVar(&dryRun, "dry-run", false, "Validate the manifest and target comments without creating drafts")
	command.Flags().BoolVar(&submit, "submit", false, "After creating drafts, publish every pending draft you own on the revision; never override warnings")
	return command
}

func newRateCommand(app *appOptions, revision string) *cobra.Command {
	var helpful, unhelpful bool
	command := &cobra.Command{
		Use:   "rate COMMENT_ID...",
		Short: "Rate Review Helper feedback (Mozilla only)",
		Long: "Send helpful or unhelpful ratings immediately through Mozilla Review Helper.\n" +
			"Use exact comment ids from the timeline and obtain approval for the rating;\n" +
			"this is not a draft action and does not publish other pending drafts.",
		GroupID: "mozilla",
		Args:    cobra.MinimumNArgs(1),
		PreRunE: func(_ *cobra.Command, _ []string) error {
			if helpful == unhelpful {
				return fmt.Errorf("exactly one of --helpful or --unhelpful is required")
			}
			return nil
		},
		RunE: func(command *cobra.Command, args []string) error {
			name := "rate-unhelpful"
			if helpful {
				name = "rate-helpful"
			}
			return app.execute(command.Context(), name, true, true, func(service *feedbackService) (any, error) {
				return service.rate(revision, args, helpful)
			})
		},
	}
	command.Flags().BoolVar(&helpful, "helpful", false, "Rate the comments helpful")
	command.Flags().BoolVar(&unhelpful, "unhelpful", false, "Rate the comments unhelpful")
	return command
}

func newAIReviewCommand(app *appOptions, revision string) *cobra.Command {
	command := newContextActionCommand(app, revision, "ai-review", "Request a Review Helper AI review (Mozilla only)", false, true, func(service *feedbackService, revision string) (any, error) {
		return service.requestAIReview(revision)
	})
	command.GroupID = "mozilla"
	command.Long = "Immediately request an AI review through Mozilla Review Helper, not as a draft.\n" +
		"Request approval only after the relevant changes are published and the user\n" +
		"has selected the AI reviewer. This does not submit pending inline drafts."
	return command
}

type revisionAction func(*feedbackService, string) (any, error)

func newContextActionCommand(app *appOptions, revision, name, short string, requireToken, requireCookie bool, action revisionAction) *cobra.Command {
	return &cobra.Command{
		Use:   name,
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			return app.execute(command.Context(), name, requireToken, requireCookie, func(service *feedbackService) (any, error) {
				return action(service, revision)
			})
		},
	}
}

func (app *appOptions) execute(
	ctx context.Context,
	command string,
	requireToken, requireCookie bool,
	action func(*feedbackService) (any, error),
) error {
	credentials, err := resolveCredentials(ctx, credentialOptions{
		host: app.host, configPath: app.config, firefoxProfile: app.firefoxProfile,
		firefoxCookies: app.firefoxCookies || app.firefoxProfile != "",
		requireToken:   requireToken, requireCookie: requireCookie,
	})
	if err != nil {
		return err
	}
	result, err := action(newFeedbackService(ctx, credentials, requireToken, requireCookie))
	if err != nil {
		var resultError interface{ commandResult() any }
		if errors.As(err, &resultError) {
			if outputErr := app.outputResult(command, resultError.commandResult()); outputErr != nil {
				return outputErr
			}
		}
		return err
	}
	return app.outputResult(command, result)
}

func newFeedbackService(ctx context.Context, credentials credentials, requireToken, requireCookie bool) *feedbackService {
	client := httpTransport{client: defaultHTTPClient(credentials.host)}
	requests := transportFunc(func(
		method, target string,
		headers http.Header,
		data io.Reader,
	) (transportResponse, error) {
		return client.Request(ctx, method, target, headers, data)
	})
	service := &feedbackService{}
	if requireToken {
		service.conduit = &conduitClient{host: credentials.host, token: credentials.token, transport: requests}
	}
	if requireCookie {
		service.web = &webClient{host: credentials.host, cookie: credentials.cookie, transport: requests}
	}
	return service
}

// list queries every .arcrc host when no host is selected and several are available.
func (app *appOptions) list(ctx context.Context, role, status string, modifiedAfter *int64, limit int, after string) error {
	run := func(service *feedbackService) (any, error) {
		return service.listRevisions(role, status, modifiedAfter, limit, after)
	}
	options := credentialOptions{host: app.host, configPath: app.config}
	_, err := resolveCredentials(ctx, options)
	ambiguous, ok := errors.AsType[*ambiguousHostError](err)
	if !ok || os.Getenv("PHAB_FEEDBACK_TOKEN") != "" {
		return app.execute(ctx, "list", true, false, run)
	}
	if after != "" {
		return fmt.Errorf("--after cursors belong to a single host; select one with --host")
	}
	options.requireToken = true
	result := multiHostListResult{Hosts: make([]hostListResult, len(ambiguous.hosts))}
	var wait sync.WaitGroup
	for index, host := range ambiguous.hosts {
		result.Hosts[index].Host = host
		wait.Go(func() {
			entry := &result.Hosts[index]
			hostOptions := options
			hostOptions.host = host
			credentials, err := resolveCredentials(ctx, hostOptions)
			if err == nil {
				var listed revisionListResult
				listed, err = newFeedbackService(ctx, credentials, true, false).listRevisions(role, status, modifiedAfter, limit, after)
				entry.Result = &listed
			}
			if err != nil {
				entry.Result = nil
				entry.Error = err.Error()
			}
		})
	}
	wait.Wait()
	if err := app.outputResult("list-hosts", result); err != nil {
		return err
	}
	for _, entry := range result.Hosts {
		if entry.Error != "" {
			return &commandStatusError{}
		}
	}
	return nil
}

func (app *appOptions) outputResult(command string, result any) error {
	if app.format == "text" {
		text, err := renderText(command, result)
		if err != nil {
			return err
		}
		_, err = lipgloss.Fprintln(app.stdout, text)
		return err
	}
	encoder := json.NewEncoder(app.stdout)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	return encoder.Encode(result)
}

func validateFormat(format string) error {
	if !slices.Contains([]string{"json", "text"}, format) {
		return fmt.Errorf("invalid --format value %q", format)
	}
	return nil
}

func addMessageFlags(command *cobra.Command, options *messageOptions) {
	command.Flags().StringVar(&options.message, "message", "", "Message text")
	command.Flags().StringVar(&options.messageFile, "message-file", "", "Read message from a file, or use - for stdin")
	command.PreRunE = func(command *cobra.Command, _ []string) error {
		options.messageSet = command.Flags().Changed("message")
		options.messageFileSet = command.Flags().Changed("message-file")
		if options.messageSet && options.messageFileSet {
			return fmt.Errorf("--message and --message-file are mutually exclusive")
		}
		return nil
	}
}

func readMessage(options messageOptions, stdin io.Reader) (string, error) {
	var data []byte
	var err error
	switch {
	case options.messageSet:
		data = []byte(options.message)
	case options.messageFile == "-":
		data, err = io.ReadAll(stdin)
	case options.messageFileSet:
		data, err = os.ReadFile(options.messageFile)
		if err != nil {
			return "", fmt.Errorf("could not read message file: %s", options.messageFile)
		}
	case stdinAvailable(stdin):
		data, err = io.ReadAll(stdin)
	default:
		return "", fmt.Errorf("provide --message, --message-file, or redirected stdin")
	}
	if err != nil {
		return "", fmt.Errorf("could not read message: %w", err)
	}
	message := string(data)
	if strings.TrimSpace(message) == "" {
		return "", fmt.Errorf("message must not be empty")
	}
	return message, nil
}

func stdinAvailable(reader io.Reader) bool {
	file, ok := reader.(*os.File)
	if !ok {
		return true
	}
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice == 0
}

func parseTime(value string) (int64, error) {
	if number, err := strconv.ParseInt(value, 10, 64); err == nil {
		return number, nil
	}
	if parsed, err := iso8601.ParseString(value); err == nil {
		return parsed.Unix(), nil
	}
	return 0, fmt.Errorf("--modified-after must be an ISO 8601 time or Unix timestamp")
}

func defaultHTTPClient(host string) *http.Client {
	client := &http.Client{Timeout: 60 * time.Second}
	parsed, err := url.Parse(host)
	if err != nil || !strings.EqualFold(parsed.Hostname(), "phabricator.services.mozilla.com") {
		return client
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return client
	}
	requests := base.Clone()
	// Mozilla's front end rejects Go HTTP/2 requests with persistent HTTP 429 responses.
	requests.Protocols = new(http.Protocols)
	requests.Protocols.SetHTTP1(true)
	if requests.TLSClientConfig == nil {
		requests.TLSClientConfig = new(tls.Config)
	}
	// Clone retains ALPN settings from an initialized HTTP/2 transport.
	requests.TLSClientConfig.NextProtos = []string{"http/1.1"}
	// Mozilla also returns 429 when Go advertises hybrid ML-KEM key exchanges.
	requests.TLSClientConfig.CurvePreferences = []tls.CurveID{
		tls.X25519, tls.CurveP256, tls.CurveP384, tls.CurveP521,
	}
	client.Transport = requests
	return client
}

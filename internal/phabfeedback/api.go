package phabfeedback

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

type conduitClient struct {
	host      string
	token     string
	transport transport
}

type conduitEnvelope struct {
	Result    json.RawMessage `json:"result"`
	ErrorCode *string         `json:"error_code"`
	ErrorInfo string          `json:"error_info"`
}

type conduitMethodError struct {
	method string
	code   string
	info   string
}

func (e *conduitMethodError) Error() string {
	return fmt.Sprintf("the Conduit method %s failed: %s: %s", e.method, e.code, e.info)
}

type searchPage struct {
	Data   []map[string]any `json:"data"`
	Cursor map[string]any   `json:"cursor"`
}

func (c *conduitClient) call(method string, params map[string]any, result any) error {
	conduitParams := cloneMap(params)
	conduitParams["__conduit__"] = map[string]any{"token": c.token}
	encodedParams, err := json.Marshal(conduitParams)
	if err != nil {
		return fmt.Errorf("encode Conduit request: %w", err)
	}
	form := url.Values{
		"params":      {string(encodedParams)},
		"output":      {"json"},
		"__conduit__": {"1"},
	}
	response, err := c.transport.Request(
		http.MethodPost,
		c.host+"/api/"+method,
		http.Header{"Content-Type": {"application/x-www-form-urlencoded"}},
		strings.NewReader(form.Encode()),
	)
	if err != nil {
		return err
	}
	if _, isHTML := htmlResponseDetails(response); isHTML {
		return htmlResponseError(c.host+"/api/"+method, response, "a Conduit response")
	}
	var envelope conduitEnvelope
	if err := decodeJSON(response.Body, "Conduit method "+method, &envelope); err != nil {
		return err
	}
	if envelope.ErrorCode != nil && *envelope.ErrorCode != "" {
		info := envelope.ErrorInfo
		if info == "" {
			info = "request rejected"
		}
		info = strings.ReplaceAll(info, c.token, "[redacted]")
		return &conduitMethodError{method: method, code: *envelope.ErrorCode, info: info}
	}
	if len(envelope.Result) == 0 {
		return fmt.Errorf("the Conduit method %s returned no result", method)
	}
	if err := decodeJSON(envelope.Result, "Conduit "+method+" result", result); err != nil {
		return fmt.Errorf("the Conduit method %s returned invalid result data", method)
	}
	return nil
}

func (c *conduitClient) search(method string, constraints map[string]any, attachments map[string]any, order, after string, limit int) (searchPage, error) {
	params := map[string]any{"constraints": constraints}
	if len(attachments) > 0 {
		params["attachments"] = attachments
	}
	if order != "" {
		params["order"] = order
	}
	return c.paginate(method, params, after, limit)
}

func (c *conduitClient) paginate(method string, params map[string]any, after string, limit int) (searchPage, error) {
	var objects []map[string]any
	finalCursor := map[string]any{}
	nextAfter := after
	seen := map[string]bool{}
	if after != "" {
		seen[after] = true
	}
	for {
		pageParams := cloneMap(params)
		if nextAfter != "" {
			pageParams["after"] = nextAfter
		}
		if limit > 0 {
			remaining := limit - len(objects)
			if remaining <= 0 {
				break
			}
			pageParams["limit"] = min(remaining, 100)
		} else if _, ok := pageParams["limit"]; !ok {
			pageParams["limit"] = 100
		}
		var result searchPage
		if err := c.call(method, pageParams, &result); err != nil {
			return searchPage{}, err
		}
		page := result.Data
		if limit > 0 && len(objects)+len(page) > limit {
			page = page[:limit-len(objects)]
		}
		objects = append(objects, page...)
		cursor := result.Cursor
		if cursor == nil {
			cursor = map[string]any{}
		}
		finalCursor = cursor
		nextAfter = stringValue(cursor["after"])
		if nextAfter == "" || len(page) == 0 {
			break
		}
		if seen[nextAfter] {
			return searchPage{}, fmt.Errorf("%s returned a repeated cursor", method)
		}
		seen[nextAfter] = true
	}
	return searchPage{Data: objects, Cursor: finalCursor}, nil
}

type webClient struct {
	host               string
	cookie             string
	transport          transport
	csrfToken          string
	homepageLoaded     bool
	authenticated      bool
	reviewHelperLinked bool
	viewerPHID         string
	viewerError        error
}

var csrfPatterns = []*regexp.Regexp{
	regexp.MustCompile(`name="__csrf__"\s+value="(B@[A-Za-z0-9]+)"`),
	regexp.MustCompile(`"current":"(B@[A-Za-z0-9]+)"`),
	regexp.MustCompile(`"token":"(B@[A-Za-z0-9]+)"`),
}

func (w *webClient) csrf() (string, error) {
	if w.csrfToken != "" {
		return w.csrfToken, nil
	}
	response, err := w.transport.Request(http.MethodGet, w.host, http.Header{"Cookie": {w.cookie}}, nil)
	if err != nil {
		return "", err
	}
	body := response.Body
	w.homepageLoaded = true
	lowerBody := bytes.ToLower(body)
	w.authenticated = bytes.Contains(lowerBody, []byte("/logout/")) ||
		bytes.Contains(body, []byte(`"user":{"phid":"PHID-USER-`))
	w.reviewHelperLinked = bytes.Contains(lowerBody, []byte("reviewhelper"))
	decoded := html.UnescapeString(string(body))
	w.viewerPHID, w.viewerError = webViewerPHID(string(body))
	if w.viewerPHID != "" && w.viewerError == nil {
		w.authenticated = true
	}
	for _, pattern := range csrfPatterns {
		match := pattern.FindStringSubmatch(decoded)
		if len(match) == 2 {
			w.csrfToken = match[1]
			return w.csrfToken, nil
		}
	}
	message := fmt.Sprintf("could not extract a CSRF token from %s (HTTP %d", safeLocation(w.host), response.StatusCode)
	title, isHTML := htmlResponseDetails(response)
	if title != "" {
		message += fmt.Sprintf(", page title: %q", title)
	}
	message += ")"
	if isHTML {
		message += "; the server may have returned a bot-protection challenge"
	}
	return "", errors.New(message)
}

var (
	javelinDataTagPattern = regexp.MustCompile(`(?is)<data\b[^>]*>`)
	javelinKindPattern    = regexp.MustCompile(`\bdata-javelin-init-kind="([^"]*)"`)
	javelinPayloadPattern = regexp.MustCompile(`\bdata-javelin-init-data="([^"]*)"`)
)

func webViewerPHID(body string) (string, error) {
	var viewer string
	for _, tag := range javelinDataTagPattern.FindAllString(body, -1) {
		kind := javelinKindPattern.FindStringSubmatch(tag)
		if len(kind) != 2 || kind[1] != "behaviors" {
			continue
		}
		payload := javelinPayloadPattern.FindStringSubmatch(tag)
		if len(payload) != 2 {
			return "", fmt.Errorf("web session has invalid Javelin initialization data")
		}
		var behaviors map[string][]json.RawMessage
		if err := json.Unmarshal([]byte(html.UnescapeString(payload[1])), &behaviors); err != nil {
			return "", fmt.Errorf("web session has invalid Javelin initialization data")
		}
		for _, name := range []string{"aphlict-listen", "durable-column"} {
			for _, raw := range behaviors[name] {
				var config struct {
					Subscriptions   []string `json:"subscriptions"`
					QuicksandConfig struct {
						Subscriptions []string `json:"subscriptions"`
					} `json:"quicksandConfig"`
				}
				if err := json.Unmarshal(raw, &config); err != nil {
					return "", fmt.Errorf("web session has invalid viewer configuration")
				}
				subscriptions := config.Subscriptions
				if name == "durable-column" {
					subscriptions = config.QuicksandConfig.Subscriptions
				}
				if len(subscriptions) == 0 {
					continue
				}
				// StandardPageView appends the authenticated viewer after page objects.
				phid := subscriptions[len(subscriptions)-1]
				if !strings.HasPrefix(phid, "PHID-USER-") {
					return "", fmt.Errorf("web session has no valid viewer PHID")
				}
				if viewer != "" && viewer != phid {
					return "", fmt.Errorf("web session has conflicting viewer PHIDs")
				}
				viewer = phid
			}
		}
	}
	if viewer == "" {
		return "", fmt.Errorf("web session viewer PHID could not be determined")
	}
	return viewer, nil
}

func (w *webClient) requireViewer(phid string) error {
	if _, err := w.csrf(); err != nil {
		return err
	}
	if w.viewerError != nil {
		return fmt.Errorf("%w; use matching identifiable credentials or separately approved standalone operations", w.viewerError)
	}
	if !w.authenticated || w.viewerPHID == "" {
		return fmt.Errorf("web session is not identifiable as logged in; use separately approved standalone operations")
	}
	if w.viewerPHID != phid {
		return fmt.Errorf("browser and Conduit token belong to different users; select matching credentials before combined publication")
	}
	return nil
}

func (w *webClient) sessionAuthenticated() (bool, bool) {
	return w.authenticated, w.homepageLoaded
}

func (w *webClient) hasReviewHelper() (bool, bool) {
	return w.reviewHelperLinked, w.homepageLoaded
}

func (w *webClient) post(path string, values map[string]string) (map[string]any, error) {
	csrf, err := w.csrf()
	if err != nil {
		return nil, err
	}
	form := url.Values{}
	for key, value := range values {
		form.Set(key, value)
	}
	response, err := w.transport.Request(
		http.MethodPost,
		w.host+path,
		http.Header{
			"Cookie":             {w.cookie},
			"X-Phabricator-Csrf": {csrf},
			"Content-Type":       {"application/x-www-form-urlencoded"},
		},
		strings.NewReader(form.Encode()),
	)
	if err != nil {
		return nil, err
	}
	if _, isHTML := htmlResponseDetails(response); isHTML {
		return nil, htmlResponseError(w.host+path, response, "a JSON web response")
	}
	body := response.Body
	body = bytes.TrimPrefix(body, []byte("for (;;);"))
	payload, err := jsonObject(body, "Web endpoint "+path)
	if err != nil {
		return nil, err
	}
	if apiError := stringValue(payload["error"]); apiError != "" {
		return nil, fmt.Errorf("web endpoint %s failed: %s", path, apiError)
	}
	return payload, nil
}

func jsonObject(body []byte, operation string) (map[string]any, error) {
	var payload map[string]any
	if err := decodeJSON(body, operation, &payload); err != nil {
		return nil, err
	}
	if payload == nil {
		return nil, fmt.Errorf("%s returned an unexpected response", operation)
	}
	return payload, nil
}

func decodeJSON(body []byte, operation string, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("%s returned an invalid JSON response", operation)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("%s returned an invalid JSON response", operation)
	}
	return nil
}

func cloneMap(source map[string]any) map[string]any {
	result := make(map[string]any, len(source)+1)
	maps.Copy(result, source)
	return result
}

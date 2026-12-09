package ghclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/Interhyp/git-hubby/internal/ratelimit"
	"github.com/google/go-github/v93/github"
	"github.com/shurcooL/githubv4"
)

// GraphQLError preserves GitHub's structured error details, including the path
// and source locations associated with a failed field.
type GraphQLError struct {
	Message string `json:"message"`
	// Type identifies GitHub-specific classifications such as RATE_LIMITED.
	Type       string            `json:"type,omitempty"`
	Path       []any             `json:"path,omitempty"`
	Locations  []GraphQLLocation `json:"locations,omitempty"`
	Extensions map[string]any    `json:"extensions,omitempty"`
}

// GraphQLLocation identifies a position in the submitted document.
type GraphQLLocation struct {
	Line   int `json:"line"`
	Column int `json:"column"`
}

// GraphQLErrors contains all errors from a GraphQL response, including partial failures.
type GraphQLErrors []GraphQLError

// Error formats every returned GraphQL error as a single diagnostic message.
func (e GraphQLErrors) Error() string {
	// Include all messages rather than only the first error from githubv4.
	messages := make([]string, 0, len(e))
	for _, entry := range e {
		messages = append(messages, entry.Message)
	}
	return "GitHub GraphQL: " + strings.Join(messages, "; ")
}

// graphQLCaptureKey associates response capture state with one request context.
type graphQLCaptureKey struct{}

// graphQLResponseCapture retains response metadata and the body consumed by githubv4.
// Each request gets its own capture so concurrent calls cannot mix their results.
type graphQLResponseCapture struct {
	response *http.Response
	body     bytes.Buffer
}

// graphQLCaptureTransport retains each GraphQL response in the request's capture so
// executeGraphQL can classify it after githubv4 has consumed the body.
type graphQLCaptureTransport struct {
	inner http.RoundTripper
}

// RoundTrip records the response and tees its body into the capture attached to the request.
func (t graphQLCaptureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.inner.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}
	capture, _ := req.Context().Value(graphQLCaptureKey{}).(*graphQLResponseCapture)
	if capture == nil {
		return resp, nil
	}
	capture.response = resp
	// A redirect can reuse the request context; keep only the latest response body.
	capture.body.Reset()
	if resp.Body != nil {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(resp.Body, &capture.body), resp.Body}
	}
	return resp, nil
}

// QueryGraphQL executes one githubv4 query into a pointer to a query struct.
// Variables must use githubv4-compatible types; partial data may accompany an error.
func (g *GitHubClientWrapper) QueryGraphQL(ctx context.Context, query any, variables map[string]any) error {
	// Use the common execution path so queries receive the same quota and error handling as mutations.
	return g.executeGraphQL(ctx, query, variables, func(ctx context.Context) error {
		return g.graphQLClient.Query(ctx, query, variables)
	})
}

// MutateGraphQL executes one githubv4 mutation into a pointer to a mutation struct.
// It supplies input as the $input variable without modifying the caller's variables.
func (g *GitHubClientWrapper) MutateGraphQL(ctx context.Context, mutation any, input githubv4.Input, variables map[string]any) error {
	// githubv4 derives the $input variable type by reflection, which fails for an untyped nil.
	if input == nil {
		return errors.New("GitHub GraphQL mutation input cannot be nil")
	}
	// githubv4 writes the input into its variables map, so isolate the caller's map first.
	variables = maps.Clone(variables)
	return g.executeGraphQL(ctx, mutation, variables, func(ctx context.Context) error {
		return g.graphQLClient.Mutate(ctx, mutation, input, variables)
	})
}

// executeGraphQL validates githubv4 inputs and executes one operation with
// GraphQL-specific transport and error handling.
func (g *GitHubClientWrapper) executeGraphQL(ctx context.Context, target any, variables map[string]any, execute func(context.Context) error) error {
	// githubv4 derives the operation and variable types through reflection.
	value := reflect.ValueOf(target)
	if !value.IsValid() || value.Kind() != reflect.Pointer || value.IsNil() || value.Elem().Kind() != reflect.Struct {
		return errors.New("GitHub GraphQL query or mutation must be a non-nil pointer to a struct")
	}
	for name, variable := range variables {
		if variable == nil {
			return fmt.Errorf("GitHub GraphQL variable %q must have a type; use a typed nil pointer for null", name)
		}
	}
	if g.graphQLClient == nil {
		return errors.New("GitHub GraphQL client is not configured")
	}
	if err := g.checkGraphQLRateLimit(ctx); err != nil {
		return err
	}
	capture := &graphQLResponseCapture{}
	// Attach a request-local capture before githubv4 consumes and closes the response.
	ctx = context.WithValue(ctx, graphQLCaptureKey{}, capture)
	err := execute(ctx)
	return g.graphQLResponseError(capture, err)
}

// graphQLEnvelope is the response document shared by error handling and rate-limit detection.
type graphQLEnvelope struct {
	Data   json.RawMessage `json:"data"`
	Errors GraphQLErrors   `json:"errors"`
}

// graphQLResponseError combines githubv4 errors with captured GraphQL and rate-limit
// details, and rejects successful responses that contain neither data nor errors.
func (g *GitHubClientWrapper) graphQLResponseError(capture *graphQLResponseCapture, clientErr error) error {
	// A transport or authentication failure can occur before any response is captured.
	resp := capture.response
	if resp == nil {
		if clientErr == nil {
			return errors.New("GitHub GraphQL request returned no response")
		}
		return fmt.Errorf("execute GitHub GraphQL request: %w", clientErr)
	}

	// GitHub can return errors and partial data with HTTP 200, so inspect the envelope
	// independently of githubv4's error and retain all structured errors.
	var envelope graphQLEnvelope
	decodeErr := json.Unmarshal(capture.body.Bytes(), &envelope)
	rateLimitErr := g.graphQLRateLimitError(resp, envelope.Errors)
	if resp.StatusCode != http.StatusOK {
		return graphQLHTTPError(resp, capture.body.Bytes(), envelope.Errors, rateLimitErr, clientErr)
	}
	if decodeErr != nil {
		return errors.Join(fmt.Errorf("decode GitHub GraphQL response: %w", decodeErr), clientErr)
	}
	if len(envelope.Errors) > 0 {
		return errors.Join(envelope.Errors, clientErr, rateLimitErr)
	}
	// A successful GraphQL response must contain an object in its data field.
	data := bytes.TrimSpace(envelope.Data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		return errors.Join(errors.New("GitHub GraphQL response contains no data or errors"), clientErr)
	}
	if data[0] != '{' {
		return errors.Join(errors.New("GitHub GraphQL data must be an object"), clientErr)
	}
	return clientErr
}

// graphQLRateLimited reports whether a response signals a rate limit. It relies only on
// structured signals: the RATE_LIMITED error type, the HTTP status and rate-limit headers.
func graphQLRateLimited(resp *http.Response, graphQLErrors GraphQLErrors) bool {
	if resp.StatusCode == http.StatusTooManyRequests {
		return true
	}
	for _, entry := range graphQLErrors {
		if entry.Type == "RATE_LIMITED" {
			return true
		}
	}
	exhausted := resp.Header.Get("X-RateLimit-Remaining") == "0"
	switch resp.StatusCode {
	case http.StatusForbidden:
		return exhausted || resp.Header.Get("Retry-After") != ""
	case http.StatusOK:
		return exhausted && len(graphQLErrors) > 0
	}
	return false
}

// graphQLRateLimitError returns a RateLimitedError for a rate-limited response and
// records the resulting cooldown in the registry.
func (g *GitHubClientWrapper) graphQLRateLimitError(resp *http.Response, graphQLErrors GraphQLErrors) error {
	if !graphQLRateLimited(resp, graphQLErrors) {
		return nil
	}

	// Match the REST limiter: prefer Retry-After, then the reset header, with one minute as fallback.
	headers := resp.Header
	now := time.Now()
	reset := now.Add(time.Minute)
	if retryAfterSeconds, err := strconv.ParseInt(headers.Get("Retry-After"), 10, 64); err == nil && retryAfterSeconds > 0 {
		reset = now.Add(time.Duration(retryAfterSeconds) * time.Second)
	} else if epoch, err := strconv.ParseInt(headers.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		if resetAt := time.Unix(epoch, 0); resetAt.After(now) {
			reset = resetAt
			// The registry has already recorded the exhausted quota, so prefer its reset with grace period.
			if headers.Get("X-RateLimit-Remaining") == "0" && g.registry != nil {
				if stalled, delay := g.registry.ShouldStall(g.orgLogin, ratelimit.CategoryGraphQL); stalled {
					reset = now.Add(delay)
				}
			}
		}
	}
	if g.registry != nil {
		reset = g.registry.SetCooldown(g.orgLogin, ratelimit.CategoryGraphQL, reset, g.installationID)
	}
	return &RateLimitedError{ResetTime: reset}
}

// graphQLHTTPError reconstructs GitHub HTTP errors and includes any GraphQL or
// rate-limit details returned with a non-200 response.
func graphQLHTTPError(resp *http.Response, body []byte, graphQLErrors GraphQLErrors, rateErr, clientErr error) error {
	// CheckResponse consumes the body, so reconstruct it to preserve the standard
	// go-github error types without reusing githubv4's already-closed response body.
	httpResponse := *resp
	httpResponse.Body = io.NopCloser(bytes.NewReader(body))
	httpErr := github.CheckResponse(&httpResponse)
	_ = httpResponse.Body.Close()
	var gqlErr error
	if len(graphQLErrors) > 0 {
		gqlErr = graphQLErrors
	}
	// Keep each error discoverable via errors.As for controller requeue decisions.
	return errors.Join(fmt.Errorf("execute GitHub GraphQL request: %w", clientErr), httpErr, gqlErr, rateErr)
}

// GraphQLPage contains one page of typed items and the information needed to
// fetch the next page in either forward or backward traversal.
type GraphQLPage[T any] struct {
	Items []T
	// Cursor identifies the next page when HasMore is true.
	Cursor githubv4.String
	// HasMore indicates that the page fetcher can retrieve another page.
	HasMore bool
}

// IterateGraphQL fetches pages on demand and yields their items in page traversal order.
// The fetch function executes a query and extracts its items, next cursor, and
// continuation flag. initialCursor may be nil to start at the beginning. Errors
// are yielded once with the zero item; breaking iteration prevents further fetches.
func IterateGraphQL[T any](
	ctx context.Context,
	initialCursor *githubv4.String,
	fetchPage func(context.Context, *githubv4.String) (GraphQLPage[T], error),
) iter.Seq2[T, error] {
	// Returning the sequence without fetching keeps the first request lazy.
	return func(yield func(T, error) bool) {
		var zero T
		if fetchPage == nil {
			yield(zero, errors.New("GitHub GraphQL page fetcher cannot be nil"))
			return
		}
		// Track all cursors to detect cycles, and copy the initial value so fetchPage
		// cannot mutate the caller's cursor.
		seen := make(map[githubv4.String]struct{})
		var cursor *githubv4.String
		if initialCursor != nil {
			value := *initialCursor
			cursor = &value
			seen[value] = struct{}{}
		}
		for {
			// Respect cancellation before each potentially expensive page request.
			if err := ctx.Err(); err != nil {
				yield(zero, err)
				return
			}
			page, err := fetchPage(ctx, cursor)
			if err != nil {
				yield(zero, err)
				return
			}
			// Validate the next cursor before yielding this page so malformed or
			// cyclic pagination cannot silently repeat items.
			if page.HasMore {
				if page.Cursor == "" {
					yield(zero, errors.New("GitHub GraphQL page requires a cursor when more pages exist"))
					return
				}
				if _, exists := seen[page.Cursor]; exists {
					yield(zero, errors.New("GitHub GraphQL pagination repeated cursor"))
					return
				}
				seen[page.Cursor] = struct{}{}
			}
			for _, item := range page.Items {
				// Stop promptly if the context is canceled while consuming a page.
				if err := ctx.Err(); err != nil {
					yield(zero, err)
					return
				}
				// A false return means the caller stopped iteration; do not fetch again.
				if !yield(item, nil) {
					return
				}
			}
			if !page.HasMore {
				return
			}
			// Advance only after the current page has been consumed.
			cursor = new(page.Cursor)
		}
	}
}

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
	"strings"
	"time"

	"github.com/gofri/go-github-pagination/githubpagination"
	"github.com/gofri/go-github-ratelimit/v2/github_ratelimit/github_secondary_ratelimit"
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

// graphQLRequestKey marks GraphQL requests so the retry middleware does not replay them on 5xx.
type graphQLRequestKey struct{}

// graphQLCaptureKey associates response capture state with one request context.
type graphQLCaptureKey struct{}

// graphQLResponseCapture retains response metadata and the body consumed by githubv4.
// Each request gets its own capture so concurrent calls cannot mix their results.
type graphQLResponseCapture struct {
	// ctx preserves the caller's context before GraphQL-specific transport overrides.
	ctx                context.Context
	response           *http.Response
	body               bytes.Buffer
	rateLimitErr       error
	secondaryResetTime *time.Time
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
	// githubv4 writes the input into its variables map, so isolate the caller's map first.
	variables = maps.Clone(variables)
	if variables == nil {
		variables = make(map[string]any)
	}
	variables["input"] = input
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
	// REST pagination and automatic retries must not replay arbitrary GraphQL mutations.
	// Configure the secondary limiter not to wait and retry this request.
	capture := &graphQLResponseCapture{ctx: ctx}
	ctx = context.WithValue(ctx, githubpagination.ConfigOverridesKey{}, []githubpagination.Option{githubpagination.WithPaginationDisabled()})
	ctx = context.WithValue(ctx, graphQLRequestKey{}, true)
	ctx = github_secondary_ratelimit.WithOverrideConfig(ctx, github_secondary_ratelimit.WithSingleSleepLimit(0,
		func(limited *github_secondary_ratelimit.CallbackContext) {
			if limited.ResetTime != nil {
				resetTime := *limited.ResetTime
				capture.secondaryResetTime = &resetTime
			}
		},
	))
	// Attach a request-local capture before githubv4 consumes and closes the response.
	ctx = context.WithValue(ctx, graphQLCaptureKey{}, capture)
	err := execute(ctx)
	return graphQLResponseError(capture, err)
}

// graphQLResponseError combines githubv4 errors with captured GraphQL and rate-limit
// details, and rejects successful responses that contain neither data nor errors.
func graphQLResponseError(capture *graphQLResponseCapture, clientErr error) error {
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
	var envelope struct {
		Data   json.RawMessage `json:"data"`
		Errors GraphQLErrors   `json:"errors"`
	}
	decodeErr := json.Unmarshal(capture.body.Bytes(), &envelope)
	if resp.StatusCode != http.StatusOK {
		return graphQLHTTPError(resp, capture.body.Bytes(), envelope.Errors, capture.rateLimitErr, clientErr)
	}
	if decodeErr != nil {
		return errors.Join(fmt.Errorf("decode GitHub GraphQL response: %w", decodeErr), clientErr)
	}
	if len(envelope.Errors) > 0 {
		return errors.Join(envelope.Errors, clientErr, capture.rateLimitErr)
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

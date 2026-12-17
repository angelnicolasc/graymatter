package embedding

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"
)

type singleAttemptKey struct{}

// PlanCall returns the context and time budget for one provider call.
// Carry the single-attempt limit through progress reporting so expiration
// of the failure window cannot extend an already published deadline.
func PlanCall(ctx context.Context, p Provider) (context.Context, time.Duration) {
	if a, ok := p.(*Automatic); ok {
		p = a.current().active
	}
	if o, ok := p.(*OllamaProvider); ok {
		if o.attempts() > 1 {
			return ctx, 3*30*time.Second + 1500*time.Millisecond
		}
		ctx = context.WithValue(ctx, singleAttemptKey{}, o)
	}
	return ctx, 30 * time.Second
}

// CallTimeout reports the current request budget, including retry delays.
func CallTimeout(p Provider) time.Duration {
	_, timeout := PlanCall(context.Background(), p)
	return timeout
}

type checkError struct{ message string }

func (e *checkError) Error() string             { return e.message }
func (e *checkError) OpenFailureReason() string { return "provider_check" }

var modelForHint = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*$`)

// Check verifies an explicit provider before switching a store. The request
// uses fixed text and one attempt. Never include service responses or URLs
// in the error presented to a client waiting for the store.
func Check(ctx context.Context, p Provider) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	const text = "Check embedding availability."
	var vector []float32
	var err error
	switch v := p.(type) {
	case *OllamaProvider:
		vector, err = v.embed(ctx, text, 1)
	case *OpenAIProvider:
		vector, err = v.embed(ctx, text, false)
	case *VoyageProvider:
		vector, err = v.embed(ctx, text, false)
	default:
		return nil
	}
	if err == nil && len(vector) != 0 {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	message := fmt.Sprintf("embedding check failed for %s", Family(p))
	var status *ollamaStatusError
	if o, ok := p.(*OllamaProvider); ok && errors.As(err, &status) && status.status == http.StatusNotFound {
		if modelForHint.MatchString(o.model) {
			message += ". If the model is missing, run ollama pull " + o.model
		}
	}
	return &checkError{message: message}
}

package hubtest

import (
	"encoding/json"
	"testing"
)

// Decode decodes the JSON object body, failing the test when it is not one.
func Decode(t testing.TB, body []byte) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return v
}

// ErrorOf is the error_type and the message of the error envelope body,
// failing the test when body is not one.
func ErrorOf(t testing.TB, body []byte) (errorType, message string) {
	t.Helper()
	var env struct {
		Error *struct {
			ErrorType string `json:"error_type"`
			Message   string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil || env.Error == nil {
		t.Fatalf("the answer %s is no error envelope (%v)", body, err)
	}
	return env.Error.ErrorType, env.Error.Message
}

// ErrorType is the error_type of the error envelope body, failing the test
// when body is not one.
func ErrorType(t testing.TB, body []byte) string {
	t.Helper()
	errorType, _ := ErrorOf(t, body)
	return errorType
}

package e2e

import "encoding/json"

// errorType is the error_type of an error envelope, "" for any other body.
func errorType(body []byte) string {
	var e struct {
		Error struct {
			ErrorType string `json:"error_type"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	return e.Error.ErrorType
}

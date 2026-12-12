package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestBindErrorsAreUserFacing(t *testing.T) {
	// createProject binds the body before it touches the services, so a bare
	// Router is enough to exercise the real REST bind-error path.
	r := &Router{Engine: gin.New()}
	r.POST("/api/v1/projects", r.createProject)

	cases := []struct {
		name string
		body string
		want string
	}{
		{"missing required field", `{"name":""}`, "name is required"},
		{"wrong type", `{"name":5}`, "name must be a string"},
		{"malformed JSON", `{"name":`, "request body is not valid JSON"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://localhost/api/v1/projects", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
			}
			var body struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode body %q: %v", rec.Body.String(), err)
			}
			got := body.Error
			if got != tc.want {
				t.Fatalf("error = %q, want %q", got, tc.want)
			}
			for _, leak := range []string{"Key:", "Field validation", "Go struct"} {
				if strings.Contains(got, leak) {
					t.Fatalf("error %q leaks %q", got, leak)
				}
			}
		})
	}
}

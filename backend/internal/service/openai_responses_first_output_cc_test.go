package service

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOpenAIResponsesFirstOutputBudgetChatFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const metadata = "data: {\"id\":\"chatcmpl_test\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n"
	const textOutput = "data: {\"id\":\"chatcmpl_test\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"}}]}\n\n"
	const terminal = "data: {\"id\":\"chatcmpl_test\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	for _, tc := range []struct {
		name       string
		status     int
		prefix     string
		wantOutput bool
	}{
		{name: "metadata does not reset budget or commit the response", status: http.StatusOK, prefix: metadata},
		{name: "a stalled error body is also bounded", status: http.StatusServiceUnavailable},
		{name: "semantic output disarms the deadline", status: http.StatusOK, prefix: metadata + textOutput, wantOutput: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"gpt-5.5","input":"hi","stream":true}`)
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
			account := &Account{
				ID: 101, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1,
				Credentials: map[string]any{"api_key": "test", "base_url": "https://upstream.example"},
				Extra:       map[string]any{openai_compat.ExtraKeyResponsesMode: string(openai_compat.ResponsesSupportModeForceChatCompletions)},
			}
			deadline := time.Now().Add(300 * time.Millisecond)
			svc := &OpenAIGatewayService{cfg: &config.Config{}}
			svc.httpUpstream = smartRouterTextProbeMockUpstream{do: func(req *http.Request, _ int64) (*http.Response, error) {
				require.Equal(t, "/v1/chat/completions", req.URL.Path)
				reader, writer := io.Pipe()
				go func() {
					defer writer.Close()
					if _, err := io.WriteString(writer, tc.prefix); err != nil {
						return
					}
					// The simulated upstream would finish after the original budget.
					later := time.NewTimer(time.Until(deadline) + 150*time.Millisecond)
					defer later.Stop()
					select {
					case <-req.Context().Done():
						_ = writer.CloseWithError(req.Context().Err())
					case <-later.C:
						if tc.status == http.StatusOK {
							_, _ = io.WriteString(writer, terminal)
						}
					}
				}()
				return &http.Response{StatusCode: tc.status, Header: http.Header{}, Body: reader}, nil
			}}
			ctx := WithOpenAIResponsesFirstOutputBudget(c.Request.Context(), deadline, time.Second, true)
			_, err := svc.Forward(ctx, c, account, body)
			if tc.wantOutput {
				require.NoError(t, err)
				require.Contains(t, recorder.Body.String(), `"delta":"OK"`)
				require.Contains(t, recorder.Body.String(), "response.completed")
				return
			}
			require.ErrorIs(t, err, ErrOpenAIResponsesFirstOutputBudgetExhausted)
			require.False(t, c.Writer.Written())
			require.Empty(t, recorder.Body.String())
		})
	}
}

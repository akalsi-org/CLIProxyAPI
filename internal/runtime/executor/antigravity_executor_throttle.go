package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// A bare RESOURCE_EXHAUSTED names no limit and gives no retry guidance. Google
// returns it for short-term throttling while account quota remains, so the
// account quota summary separates real exhaustion from throttling.
const (
	// The conductor floors supplied retry delays at ten seconds.
	antigravityThrottleBaseCooldown = 10 * time.Second
	antigravityThrottleMaxCooldown  = time.Minute
	antigravityQuotaSummaryCacheTTL = 30 * time.Second
	antigravityQuotaSummaryPath     = "/v1internal:retrieveUserQuotaSummary"
)

var antigravityThrottle = helps.NewAntigravityThrottleBackoff(antigravityThrottleBaseCooldown, antigravityThrottleMaxCooldown)

type antigravityQuotaSummaryEntry struct {
	fetchedAt time.Time
	body      []byte
}

// antigravityQuotaSummaryByAuth caches one quota summary per credential so
// concurrent throttling responses do not each query Google.
var antigravityQuotaSummaryByAuth sync.Map

func antigravityThrottleKey(auth *cliproxyauth.Auth, model string) string {
	if auth == nil {
		return "\x00" + model
	}
	return auth.ID + "\x00" + model
}

// resetAntigravityThrottle ends the backoff ladder after an accepted request.
func resetAntigravityThrottle(auth *cliproxyauth.Auth, model string) {
	antigravityThrottle.Reset(antigravityThrottleKey(auth, model))
}

// isAntigravityBareResourceExhausted reports a 429 RESOURCE_EXHAUSTED with no
// retry guidance and no quota or credits reason.
func isAntigravityBareResourceExhausted(statusCode int, body []byte) bool {
	if statusCode != http.StatusTooManyRequests || antigravityHasExplicitCreditsBalanceExhaustedReason(body) {
		return false
	}
	decision := decideAntigravity429(body)
	return decision.kind == antigravity429DecisionFullQuotaExhausted && decision.reason == "resource_exhausted"
}

func newAntigravityStatusErrWithConfig(cfg *config.Config, statusCode int, body []byte) statusErr {
	return applyAntigravityCoolingPolicy(cfg, newAntigravityStatusErrWithHeaders(statusCode, nil, body), statusCode, body)
}

func applyAntigravityCoolingPolicy(cfg *config.Config, err statusErr, statusCode int, body []byte) statusErr {
	if err.requestScoped || err.requestStop {
		if statusCode == http.StatusTooManyRequests && err.credentialScoped && err.retryAfter == nil && antigravityHasExplicitCreditsBalanceExhaustedReason(body) {
			delay := antigravityBareResourceExhaustedCooldown
			err.retryAfter = &delay
		}
		return err
	}
	if statusCode != http.StatusTooManyRequests {
		return err
	}
	// A credential-wide hold would also block the opted-in paid fallback.
	// Preserve upstream scope and reset guidance for the credits scheduler.
	if antigravityCreditsRetryEnabled(cfg) && err.retryAfter != nil {
		return err
	}
	modelLevelCooling := cfg != nil && cfg.Antigravity.ModelLevelCooling
	if modelLevelCooling && strings.EqualFold(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.status").String()), "RESOURCE_EXHAUSTED") {
		// The opt-in changes scope, not provider reset guidance. Explicit quota
		// exhaustion remains credential-wide without proven narrower dimensions.
		explicitQuota := antigravityHasExplicitCreditsBalanceExhaustedReason(body)
		for _, detail := range ojson.GetBytesNoCopy(body, "error.details").Array() {
			if detail.Get("@type").String() == "type.googleapis.com/google.rpc.ErrorInfo" &&
				strings.EqualFold(strings.TrimSpace(detail.Get("reason").String()), "QUOTA_EXHAUSTED") {
				explicitQuota = true
				break
			}
		}
		lowerBody := strings.ToLower(string(body))
		for _, keyword := range antigravityQuotaExhaustedKeywords {
			if strings.Contains(lowerBody, keyword) {
				explicitQuota = true
				break
			}
		}
		err.credentialScoped = explicitQuota
		if err.retryAfter == nil {
			delay := antigravityBareResourceExhaustedCooldown
			err.retryAfter = &delay
		}
		return err
	}
	if decideAntigravity429(body).kind != antigravity429DecisionFullQuotaExhausted {
		return err
	}
	// Legacy policy holds the credential and supplies missing reset guidance.
	// The conductor must not retry each model on its one-second ladder.
	err.credentialScoped = true
	if err.retryAfter == nil {
		delay := antigravityBareResourceExhaustedCooldown
		err.retryAfter = &delay
	}
	return err
}

// Preserve provider reset guidance. Only bare responses need a quota probe.
func (e *AntigravityExecutor) antigravityUpstreamStatus(ctx context.Context, auth *cliproxyauth.Auth, model string, statusCode int, headers http.Header, body []byte) statusErr {
	var cfg *config.Config
	if e != nil {
		cfg = e.cfg
	}
	upstream := newAntigravityStatusErrWithHeaders(statusCode, headers, body)
	err := applyAntigravityCoolingPolicy(cfg, upstream, statusCode, body)
	if e == nil || err.requestStop || err.requestScoped || upstream.retryAfter != nil ||
		!isAntigravityBareResourceExhausted(statusCode, body) || antigravityCoolingDisabled(auth, cfg) {
		return err
	}
	token := ""
	if auth != nil {
		token = metaStringValue(auth.Metadata, "access_token")
	}
	err.credentialScoped = false
	if until, exhausted := e.antigravityQuotaExhaustedUntil(ctx, auth, token, model); exhausted {
		delay := max(time.Until(until), antigravityThrottleBaseCooldown)
		err.retryAfter = &delay
		log.Infof("antigravity executor: quota exhausted for model %s; cooling until %s", model, until.UTC().Format(time.RFC3339))
		return err
	}
	delay := antigravityThrottle.Next(antigravityThrottleKey(auth, model))
	err.retryAfter = &delay
	log.Infof("antigravity executor: throttled without retry guidance for model %s; backing off %s", model, delay.Round(time.Millisecond))
	return err
}

// antigravityQuotaExhaustedUntil reports when the exhausted quota for model's
// group resets. A failed lookup reports no exhaustion.
func (e *AntigravityExecutor) antigravityQuotaExhaustedUntil(ctx context.Context, auth *cliproxyauth.Auth, token, model string) (time.Time, bool) {
	if auth == nil || strings.TrimSpace(token) == "" {
		return time.Time{}, false
	}
	now := time.Now()
	if cached, ok := antigravityQuotaSummaryByAuth.Load(auth.ID); ok {
		entry := cached.(antigravityQuotaSummaryEntry)
		if now.Sub(entry.fetchedAt) < antigravityQuotaSummaryCacheTTL {
			return antigravityQuotaGroupExhaustedUntil(entry.body, model, now)
		}
	}
	body, errFetch := e.fetchAntigravityQuotaSummary(ctx, auth, token)
	if errFetch != nil {
		log.Warnf("antigravity executor: quota summary unavailable: %v", errFetch)
		return time.Time{}, false
	}
	antigravityQuotaSummaryByAuth.Store(auth.ID, antigravityQuotaSummaryEntry{fetchedAt: now, body: body})
	return antigravityQuotaGroupExhaustedUntil(body, model, now)
}

func (e *AntigravityExecutor) fetchAntigravityQuotaSummary(ctx context.Context, auth *cliproxyauth.Auth, token string) ([]byte, error) {
	projectID, _ := e.projectIDForRequest(ctx, auth, token, false)
	reqBody, errMarshal := json.Marshal(map[string]string{"project": projectID})
	if errMarshal != nil {
		return nil, errMarshal
	}
	endpointURL := strings.TrimSuffix(resolveAntigravityRequestBaseURL(auth), "/") + antigravityQuotaSummaryPath
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(reqBody))
	if errReq != nil {
		return nil, errReq
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", resolveUserAgent(auth))

	httpClient := newAntigravityHTTPClient(ctx, e.cfg, auth, 0)
	httpResp, errDo := helps.WithAntigravityHTTPClientTrace(httpClient, auth, "quota_summary").Do(httpReq)
	if errDo != nil {
		return nil, errDo
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("antigravity executor: close quota summary response body error: %v", errClose)
		}
	}()
	body, errRead := io.ReadAll(io.LimitReader(httpResp.Body, 1<<20))
	if errRead != nil {
		return nil, errRead
	}
	if httpResp.StatusCode != http.StatusOK {
		return nil, statusErr{code: httpResp.StatusCode, msg: "quota summary request failed"}
	}
	return body, nil
}

// antigravityQuotaGroupExhaustedUntil returns the latest future reset among
// exhausted buckets in the quota group that contains model. Proto3 JSON omits
// a zero remainingFraction, so a missing value means an exhausted bucket.
func antigravityQuotaGroupExhaustedUntil(body []byte, model string, now time.Time) (time.Time, bool) {
	family := "Gemini"
	switch lower := strings.ToLower(model); {
	case strings.HasPrefix(lower, "claude"):
		family = "Claude"
	case strings.HasPrefix(lower, "gpt"):
		family = "GPT"
	}
	var until time.Time
	for _, group := range ojson.GetBytesNoCopy(body, "groups").Array() {
		if !strings.Contains(group.Get("displayName").String()+" "+group.Get("description").String(), family) {
			continue
		}
		for _, bucket := range group.Get("buckets").Array() {
			if bucket.Get("remainingFraction").Float() > 0 {
				continue
			}
			reset, errParse := time.Parse(time.RFC3339, bucket.Get("resetTime").String())
			if errParse != nil || !reset.After(now) {
				continue
			}
			if reset.After(until) {
				until = reset
			}
		}
	}
	return until, !until.IsZero()
}

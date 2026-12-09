package service

import (
	"bytes"
	"context"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

var (
	combosCacheLock sync.RWMutex
	combosCache     = make(map[string]*model.Combo)

	roundRobinCounters sync.Map // map[string]*atomic.Uint64

	smartRouterSessionLock  sync.RWMutex
	smartRouterSessionCache = make(map[string]smartSessionEntry)
)

type internalComboContextKey struct{}

// WithInternalComboContext marks an in-process combo sub-request so middleware
// can distinguish trusted internal routing calls from external HTTP requests.
func WithInternalComboContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, internalComboContextKey{}, true)
}

// IsInternalComboContext reports whether ctx originates from an in-process combo sub-request.
func IsInternalComboContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(internalComboContextKey{}).(bool)
	return v
}

type ComboFallbackStep struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Reason string `json:"reason,omitempty"`
}

type ComboDecisionTrace struct {
	ComboName      string              `json:"combo_name"`
	Strategy       string              `json:"strategy"`
	SelectedModel  string              `json:"selected_model,omitempty"`
	DecisionSource string              `json:"decision_source,omitempty"`
	DecisionModel  string              `json:"decision_model,omitempty"`
	Confidence     float64             `json:"confidence,omitempty"`
	Reason         string              `json:"reason,omitempty"`
	FallbackSteps  []ComboFallbackStep `json:"fallback_steps,omitempty"`
	FusionPanels   []string            `json:"fusion_panels,omitempty"`
	FusionJudge    string              `json:"fusion_judge,omitempty"`
}

const contextKeyComboDecisionTrace = "combo_decision_trace"

func getOrInitComboDecisionTrace(c *gin.Context, combo *model.Combo) *ComboDecisionTrace {
	if c == nil || combo == nil {
		return nil
	}
	if val, exists := c.Get(contextKeyComboDecisionTrace); exists {
		if trace, ok := val.(*ComboDecisionTrace); ok && trace != nil {
			return trace
		}
	}
	trace := &ComboDecisionTrace{
		ComboName: combo.Name,
		Strategy:  combo.Strategy,
	}
	c.Set(contextKeyComboDecisionTrace, trace)
	return trace
}

// GetComboDecisionTrace returns the recorded admin-only combo decision trace on c, if any.
func GetComboDecisionTrace(c *gin.Context) *ComboDecisionTrace {
	if c == nil {
		return nil
	}
	if val, exists := c.Get(contextKeyComboDecisionTrace); exists {
		if trace, ok := val.(*ComboDecisionTrace); ok {
			return trace
		}
	}
	return nil
}

// RecordComboFallbackStep records a fallback model transition in the admin-only combo decision trace.
func RecordComboFallbackStep(c *gin.Context, fromModel, toModel, reason string) {
	if c == nil {
		return
	}
	var combo *model.Combo
	if val, exists := c.Get("active_combo"); exists {
		combo, _ = val.(*model.Combo)
	}
	trace := getOrInitComboDecisionTrace(c, combo)
	if trace == nil {
		return
	}
	trace.FallbackSteps = append(trace.FallbackSteps, ComboFallbackStep{
		From:   fromModel,
		To:     toModel,
		Reason: reason,
	})
	trace.SelectedModel = toModel
}

type smartSessionEntry struct {
	Model      string
	Confidence float64
	ExpiresAt  time.Time
}

// RouterProvider allows decoupling internal HTTP requests from the router package.
var RouterProvider func() *gin.Engine

// InitCombos loads all enabled combos into memory cache.
func InitCombos() error {
	combos, err := model.GetAllEnabledCombos()
	if err != nil {
		return err
	}
	newMap := make(map[string]*model.Combo, len(combos))
	for _, c := range combos {
		newMap[c.Name] = c
	}
	combosCacheLock.Lock()
	combosCache = newMap
	combosCacheLock.Unlock()
	return nil
}

// ReloadCombos refreshes the combos cache.
func ReloadCombos() error {
	return InitCombos()
}

// GetComboByName returns an active combo by name from cache.
func GetComboByName(name string) (*model.Combo, bool) {
	combosCacheLock.RLock()
	defer combosCacheLock.RUnlock()
	combo, ok := combosCache[name]
	return combo, ok
}

// IsCombo checks if name is an enabled combo.
func IsCombo(name string) bool {
	_, ok := GetComboByName(name)
	return ok
}

// ListEnabledCombosForGroup returns all enabled combos for a group.
func ListEnabledCombosForGroup(group string) []*model.Combo {
	combosCacheLock.RLock()
	defer combosCacheLock.RUnlock()
	list := make([]*model.Combo, 0, len(combosCache))
	for _, c := range combosCache {
		if c.HasGroup(group) {
			list = append(list, c)
		}
	}
	return list
}

// ResolveRoundRobin selects the next model in a round-robin combo.
func ResolveRoundRobin(combo *model.Combo) string {
	if len(combo.Models) == 0 {
		return ""
	}
	if len(combo.Models) == 1 {
		return combo.Models[0]
	}
	val, _ := roundRobinCounters.LoadOrStore(combo.Name, new(atomic.Uint64))
	counter := val.(*atomic.Uint64)
	idx := counter.Add(1) - 1
	return combo.Models[idx%uint64(len(combo.Models))]
}

// ExtractSessionKey extracts a session identifier for sticky routing and prompt cache retention.
func ExtractSessionKey(c *gin.Context, promptText string) string {
	if c != nil && c.Request != nil {
		if sid := c.Request.Header.Get("X-Session-ID"); sid != "" {
			return "hdr_" + sid
		}
		if cid := c.Request.Header.Get("X-Conversation-ID"); cid != "" {
			return "hdr_" + cid
		}
		if sid := c.Request.Header.Get("Session-ID"); sid != "" {
			return "hdr_" + sid
		}
	}

	h := fnv.New64a()
	if c != nil {
		userId := c.GetInt("id")
		tokenId := c.GetInt("token_id")
		_, _ = fmt.Fprintf(h, "u%d_t%d_", userId, tokenId)
	}

	// Use prefix of prompt text for turn / conversation root affinity
	sample := promptText
	if len(sample) > 256 {
		sample = sample[:256]
	}
	_, _ = h.Write([]byte(sample))
	return fmt.Sprintf("fnv_%x", h.Sum64())
}

type decisionResponse struct {
	SelectedModel string  `json:"selected_model"`
	Confidence    float64 `json:"confidence"`
	Reason        string  `json:"reason"`
}

// QueryDecisionModel asks a System One decision model to pick the optimal model from the candidate list.
// It also returns why the selection landed where it did, for the smart-router decision log.
func QueryDecisionModel(ctx context.Context, c *gin.Context, combo *model.Combo, promptText string) (string, float64, string) {
	defaultModel := combo.Models[0]
	decisionModel := ""
	customPrompt := ""
	if combo.Settings != nil {
		decisionModel = combo.Settings.DecisionModel
		customPrompt = combo.Settings.DecisionPrompt
	}
	if decisionModel == "" {
		decisionModel = defaultModel
	}

	routerEngine := RouterProvider
	if routerEngine == nil || routerEngine() == nil || c == nil {
		return defaultModel, 0.5, "router_unavailable"
	}

	systemInstruction := customPrompt
	if systemInstruction == "" {
		systemInstruction = fmt.Sprintf(
			"You are an AI model router. Given the candidate models and the user prompt, select the single most appropriate model. "+
				"Consider reasoning difficulty, task complexity, and speed. "+
				"Available models: %s. "+
				"Respond with ONLY a JSON object: {\"selected_model\": \"<model_name>\", \"confidence\": 0.0-1.0, \"reason\": \"<explanation>\"}",
			strings.Join(combo.Models, ", "),
		)
	}

	samplePrompt := promptText
	if len(samplePrompt) > 1000 {
		samplePrompt = samplePrompt[:1000]
	}

	reqPayload := map[string]any{
		"model": decisionModel,
		"messages": []map[string]string{
			{"role": "system", "content": systemInstruction},
			{"role": "user", "content": samplePrompt},
		},
	}

	bodyBytes, err := common.Marshal(reqPayload)
	if err != nil {
		return defaultModel, 0.5, "marshal_error"
	}

	reqCtx, cancel := context.WithTimeout(WithInternalComboContext(ctx), 3*time.Second)
	defer cancel()

	subReq := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "/v1/chat/completions", bytes.NewReader(bodyBytes))
	subReq.Header.Set("Content-Type", "application/json")
	if c.Request != nil {
		subReq.Header.Set("Authorization", c.Request.Header.Get("Authorization"))
	}
	subReq.Header.Set("X-Internal-Combo", "true")

	w := httptest.NewRecorder()
	routerEngine().ServeHTTP(w, subReq)

	if w.Code >= 400 {
		logger.LogWarn(c, common.LogText("smart_router decision model returned code %d", w.Code))
		return defaultModel, 0.5, "decision_model_error"
	}

	var completion struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}

	if err := common.Unmarshal(w.Body.Bytes(), &completion); err != nil || len(completion.Choices) == 0 {
		return defaultModel, 0.5, "decision_parse_error"
	}

	rawContent := strings.TrimSpace(completion.Choices[0].Message.Content)
	if start := strings.Index(rawContent, "{"); start >= 0 {
		if end := strings.LastIndex(rawContent, "}"); end > start {
			rawContent = rawContent[start : end+1]
		}
	}
	var decision decisionResponse
	if err := common.UnmarshalJsonStr(rawContent, &decision); err != nil {
		return defaultModel, 0.5, "decision_parse_error"
	}

	selected := strings.TrimSpace(decision.SelectedModel)
	if slices.Contains(combo.Models, selected) {
		conf := decision.Confidence
		if conf <= 0 {
			conf = 0.8
		}
		return selected, conf, strings.TrimSpace(decision.Reason)
	}

	return defaultModel, 0.5, "decision_model_not_in_combo"
}

// ResolveSmartRouter selects the optimal model according to the configured Smart Router mode.
func ResolveSmartRouter(ctx context.Context, c *gin.Context, combo *model.Combo, promptText string) string {
	if len(combo.Models) == 0 {
		return ""
	}
	if len(combo.Models) == 1 {
		return combo.Models[0]
	}

	mode := model.ComboSmartModeSmartSwitch
	hysteresis := 0.2
	if combo.Settings != nil {
		if combo.Settings.SmartMode != "" {
			mode = combo.Settings.SmartMode
		}
		if combo.Settings.HysteresisThreshold > 0 {
			hysteresis = combo.Settings.HysteresisThreshold
		}
	}

	sessionKey := fmt.Sprintf("%s_%s", combo.Name, ExtractSessionKey(c, promptText))

	// Clean up expired cache entries periodically
	now := time.Now()

	switch mode {
	case model.ComboSmartModeStrictLock:
		smartRouterSessionLock.RLock()
		entry, found := smartRouterSessionCache[sessionKey]
		smartRouterSessionLock.RUnlock()
		if found && entry.ExpiresAt.After(now) && slices.Contains(combo.Models, entry.Model) {
			// +0ms latency on locked session
			logSmartRouterDecision(c, combo, entry.Model, entry.Confidence, "session_lock", "")
			return entry.Model
		}

		selectedModel, conf, reason := QueryDecisionModel(ctx, c, combo, promptText)
		smartRouterSessionLock.Lock()
		if len(smartRouterSessionCache) > 1000 {
			for k, v := range smartRouterSessionCache {
				if !v.ExpiresAt.After(now) {
					delete(smartRouterSessionCache, k)
				}
			}
		}
		smartRouterSessionCache[sessionKey] = smartSessionEntry{
			Model:      selectedModel,
			Confidence: conf,
			ExpiresAt:  now.Add(2 * time.Hour),
		}
		smartRouterSessionLock.Unlock()
		logSmartRouterDecision(c, combo, selectedModel, conf, "decision_model", reason)
		return selectedModel

	case model.ComboSmartModeSmartSwitch:
		smartRouterSessionLock.RLock()
		prevEntry, hasPrev := smartRouterSessionCache[sessionKey]
		smartRouterSessionLock.RUnlock()

		selectedModel, conf, reason := QueryDecisionModel(ctx, c, combo, promptText)

		if hasPrev && prevEntry.ExpiresAt.After(now) && slices.Contains(combo.Models, prevEntry.Model) {
			if prevEntry.Model != selectedModel {
				// Adaptive hysteresis: only switch if confidence gain exceeds threshold
				if conf-prevEntry.Confidence < hysteresis {
					// Keep previous model to preserve prompt cache retention
					logSmartRouterDecision(c, combo, prevEntry.Model, prevEntry.Confidence, "hysteresis", reason)
					return prevEntry.Model
				}
			}
		}

		smartRouterSessionLock.Lock()
		if len(smartRouterSessionCache) > 1000 {
			for k, v := range smartRouterSessionCache {
				if !v.ExpiresAt.After(now) {
					delete(smartRouterSessionCache, k)
				}
			}
		}
		smartRouterSessionCache[sessionKey] = smartSessionEntry{
			Model:      selectedModel,
			Confidence: conf,
			ExpiresAt:  now.Add(2 * time.Hour),
		}
		smartRouterSessionLock.Unlock()
		logSmartRouterDecision(c, combo, selectedModel, conf, "decision_model", reason)
		return selectedModel

	case model.ComboSmartModePerTurn:
		selectedModel, conf, reason := QueryDecisionModel(ctx, c, combo, promptText)
		logSmartRouterDecision(c, combo, selectedModel, conf, "decision_model", reason)
		return selectedModel

	default:
		logSmartRouterDecision(c, combo, combo.Models[0], 0, "combo_first_model", "")
		return combo.Models[0]
	}
}

// logSmartRouterDecision records how a Smart Router request picked its model,
// so server logs show the routing decision behind every request.
func logSmartRouterDecision(c *gin.Context, combo *model.Combo, selectedModel string, confidence float64, source, reason string) {
	if trace := getOrInitComboDecisionTrace(c, combo); trace != nil {
		trace.SelectedModel = selectedModel
		trace.DecisionSource = source
		trace.Confidence = confidence
		trace.Reason = reason
		if combo != nil && combo.Settings != nil && combo.Settings.DecisionModel != "" {
			trace.DecisionModel = combo.Settings.DecisionModel
		} else if combo != nil && len(combo.Models) > 0 {
			trace.DecisionModel = combo.Models[0]
		}
	}
	if reason == "" {
		logger.LogInfo(c, common.LogText("smart_router: combo %q selected %s via %s (confidence %.2f)", combo.Name, selectedModel, source, confidence))
		return
	}
	logger.LogInfo(c, common.LogText("smart_router: combo %q selected %s via %s (confidence %.2f, reason %q)", combo.Name, selectedModel, source, confidence, reason))
}

// GetNextFallbackModel retrieves the next candidate model in a fallback chain.
func GetNextFallbackModel(combo *model.Combo, currentIndex int) (string, int, bool) {
	if currentIndex+1 < len(combo.Models) {
		return combo.Models[currentIndex+1], currentIndex + 1, true
	}
	return "", currentIndex, false
}

// ResolveComboModel resolves a non-fusion combo to a target model and sets combo state on gin.Context.
// For fusion combos, it returns ("", true).
func ResolveComboModel(ctx context.Context, c *gin.Context, combo *model.Combo, promptText string) (string, bool) {
	if combo == nil {
		return "", false
	}
	switch combo.Strategy {
	case model.ComboStrategyFusion:
		if trace := getOrInitComboDecisionTrace(c, combo); trace != nil {
			trace.FusionPanels = slices.Clone(combo.Models)
			if combo.Settings != nil && combo.Settings.JudgeModel != "" {
				trace.FusionJudge = combo.Settings.JudgeModel
			} else if len(combo.Models) > 0 {
				trace.FusionJudge = combo.Models[0]
			}
		}
		return "", true
	case model.ComboStrategyRoundRobin:
		selected := ResolveRoundRobin(combo)
		if trace := getOrInitComboDecisionTrace(c, combo); trace != nil {
			trace.SelectedModel = selected
		}
		return selected, false
	case model.ComboStrategySmartRouter:
		selected := ResolveSmartRouter(ctx, c, combo, promptText)
		if trace := getOrInitComboDecisionTrace(c, combo); trace != nil && trace.SelectedModel == "" {
			trace.SelectedModel = selected
		}
		return selected, false
	case model.ComboStrategyFallback:
		if len(combo.Models) > 0 {
			if c != nil {
				c.Set("combo_fallback_index", 0)
			}
			if trace := getOrInitComboDecisionTrace(c, combo); trace != nil {
				trace.SelectedModel = combo.Models[0]
			}
			return combo.Models[0], false
		}
		return "", false
	default:
		return "", false
	}
}

// PanelExecutionResult stores the result of one panel model's parallel call in Fusion.
type PanelExecutionResult struct {
	ModelName string
	Content   string
	Error     error
}

// buildFusionPanelChatRequest normalizes Chat, Responses, Claude, or Gemini request bodies
// into a standard /v1/chat/completions payload so every panel model returns Choices[].Message.Content.
func buildFusionPanelChatRequest(origMap map[string]any, modelName string) map[string]any {
	panelReq := map[string]any{
		"model":  modelName,
		"stream": false,
	}
	if temp, ok := origMap["temperature"]; ok {
		panelReq["temperature"] = temp
	}
	if maxTok, ok := origMap["max_tokens"]; ok {
		panelReq["max_tokens"] = maxTok
	} else if maxOut, ok := origMap["max_output_tokens"]; ok {
		panelReq["max_tokens"] = maxOut
	}

	var msgs []map[string]any
	if sysStr, ok := origMap["system"].(string); ok && sysStr != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": sysStr})
	} else if sysArr, ok := origMap["system"].([]any); ok && len(sysArr) > 0 {
		if text := extractTextFromContentValue(sysArr); text != "" {
			msgs = append(msgs, map[string]any{"role": "system", "content": text})
		}
	}
	if instr, ok := origMap["instructions"].(string); ok && instr != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": instr})
	}
	if sysInst, ok := origMap["systemInstruction"].(map[string]any); ok {
		if parts, ok := sysInst["parts"].([]any); ok {
			if text := extractTextFromContentValue(parts); text != "" {
				msgs = append(msgs, map[string]any{"role": "system", "content": text})
			}
		}
	}

	switch {
	case origMap["messages"] != nil:
		if rawMsgs, ok := origMap["messages"].([]any); ok {
			for _, raw := range rawMsgs {
				mObj, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				role, _ := mObj["role"].(string)
				if role == "" {
					role = "user"
				}
				if text := extractTextFromContentValue(mObj["content"]); text != "" {
					msgs = append(msgs, map[string]any{"role": role, "content": text})
				} else if mObj["content"] != nil {
					msgs = append(msgs, map[string]any{"role": role, "content": mObj["content"]})
				}
			}
		}
	case origMap["input"] != nil:
		switch inp := origMap["input"].(type) {
		case string:
			if inp != "" {
				msgs = append(msgs, map[string]any{"role": "user", "content": inp})
			}
		case []any:
			for _, raw := range inp {
				item, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				role, _ := item["role"].(string)
				if role == "" {
					role = "user"
				}
				if text := extractTextFromContentValue(item["content"]); text != "" {
					msgs = append(msgs, map[string]any{"role": role, "content": text})
				} else if text, ok := item["text"].(string); ok && text != "" {
					msgs = append(msgs, map[string]any{"role": role, "content": text})
				}
			}
		}
	case origMap["contents"] != nil:
		if contents, ok := origMap["contents"].([]any); ok {
			for _, raw := range contents {
				cObj, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				role, _ := cObj["role"].(string)
				if role == "model" {
					role = "assistant"
				} else if role == "" {
					role = "user"
				}
				if parts, ok := cObj["parts"].([]any); ok {
					if text := extractTextFromContentValue(parts); text != "" {
						msgs = append(msgs, map[string]any{"role": role, "content": text})
					}
				}
			}
		}
	case origMap["prompt"] != nil:
		if p, ok := origMap["prompt"].(string); ok && p != "" {
			msgs = append(msgs, map[string]any{"role": "user", "content": p})
		}
	}

	if len(msgs) == 0 {
		msgs = []map[string]any{{"role": "user", "content": ExtractConversationTextFromRequestMap(origMap)}}
	}
	panelReq["messages"] = msgs
	return panelReq
}

// ExecuteFusionParallel executes all models in a fusion combo panel concurrently.
func ExecuteFusionParallel(ctx context.Context, c *gin.Context, combo *model.Combo, originalBody []byte) []PanelExecutionResult {
	models := combo.Models
	results := make([]PanelExecutionResult, len(models))

	routerEngine := RouterProvider
	if routerEngine == nil || routerEngine() == nil {
		for i, m := range models {
			results[i] = PanelExecutionResult{ModelName: m, Error: fmt.Errorf("router engine unavailable")}
		}
		return results
	}

	var wg sync.WaitGroup
	for i, m := range models {
		wg.Add(1)
		go func(index int, modelName string) {
			defer wg.Done()

			// Build normalized OpenAI chat completions body for this panel model
			var origMap map[string]any
			if err := common.Unmarshal(originalBody, &origMap); err != nil {
				results[index] = PanelExecutionResult{ModelName: modelName, Error: err}
				return
			}
			panelReq := buildFusionPanelChatRequest(origMap, modelName)

			newBytes, err := common.Marshal(panelReq)
			if err != nil {
				results[index] = PanelExecutionResult{ModelName: modelName, Error: err}
				return
			}

			subCtx, cancel := context.WithTimeout(WithInternalComboContext(ctx), 90*time.Second)
			defer cancel()

			subReq := httptest.NewRequestWithContext(subCtx, http.MethodPost, "/v1/chat/completions", bytes.NewReader(newBytes))
			subReq.Header.Set("Content-Type", "application/json")
			if c.Request != nil {
				subReq.Header.Set("Authorization", c.Request.Header.Get("Authorization"))
			}
			subReq.Header.Set("X-Internal-Combo", "true")

			w := httptest.NewRecorder()
			routerEngine().ServeHTTP(w, subReq)

			if w.Code >= 400 {
				results[index] = PanelExecutionResult{
					ModelName: modelName,
					Error:     fmt.Errorf("panel model %s returned status %d: %s", modelName, w.Code, w.Body.String()),
				}
				return
			}

			var completion struct {
				Choices []struct {
					Message struct {
						Content string `json:"content"`
					} `json:"message"`
				} `json:"choices"`
			}

			if err := common.Unmarshal(w.Body.Bytes(), &completion); err != nil || len(completion.Choices) == 0 {
				results[index] = PanelExecutionResult{
					ModelName: modelName,
					Error:     fmt.Errorf("failed to parse completion from %s: %s", modelName, w.Body.String()),
				}
				return
			}

			results[index] = PanelExecutionResult{
				ModelName: modelName,
				Content:   completion.Choices[0].Message.Content,
			}
		}(i, m)
	}

	wg.Wait()
	return results
}

// BuildFusionSynthesisPrompt creates the judge prompt from user prompt and panel responses.
func BuildFusionSynthesisPrompt(userPrompt string, panelResults []PanelExecutionResult, customPrompt string) string {
	var sb strings.Builder
	systemPrefix := customPrompt
	if systemPrefix == "" {
		systemPrefix = "You are a master synthesis judge. Multiple AI models have answered the user's prompt. " +
			"Analyze their candidate answers, identify unique strengths, resolve factual discrepancies, " +
			"and synthesize a single authoritative, complete, and superior final answer."
	}
	sb.WriteString(systemPrefix)
	sb.WriteString("\n\n=== USER PROMPT ===\n")
	sb.WriteString(userPrompt)
	sb.WriteString("\n\n=== CANDIDATE MODEL RESPONSES ===\n")

	for _, res := range panelResults {
		if res.Error != nil || res.Content == "" {
			continue
		}
		sb.WriteString(fmt.Sprintf("\n--- Response from [%s] ---\n", res.ModelName))
		sb.WriteString(res.Content)
		sb.WriteString("\n")
	}

	sb.WriteString("\n=== END OF CANDIDATE RESPONSES ===\n")
	sb.WriteString("Provide the synthesized final response now. Do not explicitly refer to candidate models unless directly relevant to the user request.")
	return sb.String()
}

// BridgeStreamingWriter bridges an internal streaming response directly to client writer.
type BridgeStreamingWriter struct {
	GinWriter gin.ResponseWriter
	header    http.Header
	Status    int
}

func NewBridgeStreamingWriter(w gin.ResponseWriter) *BridgeStreamingWriter {
	return &BridgeStreamingWriter{
		GinWriter: w,
		header:    make(http.Header),
		Status:    http.StatusOK,
	}
}

func (b *BridgeStreamingWriter) Header() http.Header {
	return b.header
}

func (b *BridgeStreamingWriter) WriteHeader(statusCode int) {
	b.Status = statusCode
	for k, vv := range b.header {
		for _, v := range vv {
			b.GinWriter.Header().Add(k, v)
		}
	}
	b.GinWriter.WriteHeader(statusCode)
}

func (b *BridgeStreamingWriter) Write(p []byte) (int, error) {
	n, err := b.GinWriter.Write(p)
	b.GinWriter.Flush()
	return n, err
}

// ComboSupportedEndpointTypes aggregates supported endpoint types across a combo's candidate models.
func ComboSupportedEndpointTypes(combo *model.Combo) []types.EndpointType {
	defaults := []types.EndpointType{
		types.EndpointTypeOpenAI,
		types.EndpointTypeOpenAIResponse,
		types.EndpointTypeAnthropic,
	}
	if combo == nil {
		return defaults
	}
	var collected []types.EndpointType
	for _, m := range combo.Models {
		for _, ep := range model.GetModelSupportEndpointTypes(m) {
			if !slices.Contains(collected, ep) {
				collected = append(collected, ep)
			}
		}
	}
	if len(collected) == 0 {
		collected = slices.Clone(defaults)
	}
	if combo.Strategy == model.ComboStrategyFusion {
		filtered := make([]types.EndpointType, 0, len(collected))
		for _, ep := range collected {
			switch ep {
			case types.EndpointTypeOpenAI, types.EndpointTypeOpenAIResponse, types.EndpointTypeAnthropic, types.EndpointTypeGemini:
				filtered = append(filtered, ep)
			}
		}
		if len(filtered) > 0 {
			return filtered
		}
		return slices.Clone(defaults)
	}
	return collected
}

func extractTextFromContentValue(val any) string {
	switch v := val.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, item := range v {
			obj, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := obj["text"].(string); ok && text != "" {
				parts = append(parts, text)
				continue
			}
			if content, ok := obj["content"].(string); ok && content != "" {
				parts = append(parts, content)
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

// ExtractPromptFromRequestMap extracts the primary user prompt across OpenAI Chat,
// OpenAI Responses, Claude Messages, Gemini generateContent, and legacy prompt formats.
func ExtractPromptFromRequestMap(data map[string]any) string {
	if len(data) == 0 {
		return ""
	}
	// OpenAI Chat & Claude Messages
	if msgs, ok := data["messages"].([]any); ok && len(msgs) > 0 {
		for i := len(msgs) - 1; i >= 0; i-- {
			if mObj, ok := msgs[i].(map[string]any); ok {
				if role, _ := mObj["role"].(string); role == "user" {
					if text := extractTextFromContentValue(mObj["content"]); text != "" {
						return text
					}
				}
			}
		}
	}
	// OpenAI Responses API: input (string or array of items) + optional instructions
	if inputVal, exists := data["input"]; exists {
		switch inp := inputVal.(type) {
		case string:
			if inp != "" {
				return inp
			}
		case []any:
			for i := len(inp) - 1; i >= 0; i-- {
				item, ok := inp[i].(map[string]any)
				if !ok {
					continue
				}
				role, _ := item["role"].(string)
				if role != "" && role != "user" {
					continue
				}
				if text := extractTextFromContentValue(item["content"]); text != "" {
					return text
				}
				if text, ok := item["text"].(string); ok && text != "" {
					return text
				}
			}
		}
	}
	if instr, ok := data["instructions"].(string); ok && instr != "" {
		return instr
	}
	// Gemini API: contents[].parts[].text
	if contents, ok := data["contents"].([]any); ok && len(contents) > 0 {
		for i := len(contents) - 1; i >= 0; i-- {
			cObj, ok := contents[i].(map[string]any)
			if !ok {
				continue
			}
			if role, _ := cObj["role"].(string); role != "" && role != "user" {
				continue
			}
			if parts, ok := cObj["parts"].([]any); ok {
				var texts []string
				for _, p := range parts {
					if pObj, ok := p.(map[string]any); ok {
						if t, ok := pObj["text"].(string); ok && t != "" {
							texts = append(texts, t)
						}
					}
				}
				if len(texts) > 0 {
					return strings.Join(texts, "\n")
				}
			}
		}
	}
	if p, ok := data["prompt"].(string); ok {
		return p
	}
	return ""
}

// ExtractConversationTextFromRequestMap extracts full conversation text for Fusion synthesis.
func ExtractConversationTextFromRequestMap(data map[string]any) string {
	if len(data) == 0 {
		return ""
	}
	if msgs, ok := data["messages"].([]any); ok && len(msgs) > 0 {
		var parts []string
		for _, m := range msgs {
			if mObj, ok := m.(map[string]any); ok {
				role, _ := mObj["role"].(string)
				if text := extractTextFromContentValue(mObj["content"]); text != "" {
					parts = append(parts, fmt.Sprintf("%s: %s", role, text))
				}
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	if inputVal, exists := data["input"]; exists {
		var parts []string
		if instr, ok := data["instructions"].(string); ok && instr != "" {
			parts = append(parts, "system: "+instr)
		}
		switch inp := inputVal.(type) {
		case string:
			if inp != "" {
				parts = append(parts, "user: "+inp)
			}
		case []any:
			for _, rawItem := range inp {
				item, ok := rawItem.(map[string]any)
				if !ok {
					continue
				}
				role, _ := item["role"].(string)
				if role == "" {
					role = "user"
				}
				if text := extractTextFromContentValue(item["content"]); text != "" {
					parts = append(parts, fmt.Sprintf("%s: %s", role, text))
				} else if text, ok := item["text"].(string); ok && text != "" {
					parts = append(parts, fmt.Sprintf("%s: %s", role, text))
				}
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	if contents, ok := data["contents"].([]any); ok && len(contents) > 0 {
		var parts []string
		for _, rawContent := range contents {
			cObj, ok := rawContent.(map[string]any)
			if !ok {
				continue
			}
			role, _ := cObj["role"].(string)
			if role == "" {
				role = "user"
			}
			if rawParts, ok := cObj["parts"].([]any); ok {
				var texts []string
				for _, p := range rawParts {
					if pObj, ok := p.(map[string]any); ok {
						if t, ok := pObj["text"].(string); ok && t != "" {
							texts = append(texts, t)
						}
					}
				}
				if len(texts) > 0 {
					parts = append(parts, fmt.Sprintf("%s: %s", role, strings.Join(texts, "\n")))
				}
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	if p, ok := data["prompt"].(string); ok {
		return p
	}
	return ""
}

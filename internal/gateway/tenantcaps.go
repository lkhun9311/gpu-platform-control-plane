/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// The two caps a tenant's policy sets on what one request may ask for and on how many may be open.
// Each is read from the policy the request was admitted under, so an edit holds for the next request and needs no restart.

const (
	// codeOutputLimit refuses a request whose output limit is over the policy's cap, or cannot be held to it.
	codeOutputLimit = "output_limit"
	// fieldMaxTokens is the name every pinned engine reads, so it is the one the gateway writes.
	fieldMaxTokens = "max_tokens"
)

// outputLimitFields is every name by which a chat completion tells the engine how much output it may produce.
//
// They are the two that vLLM v0.27.1 and v0.32.0, the releases the CRD pins, read in ChatCompletionRequest.
// vLLM takes max_completion_tokens unless it is null and max_tokens otherwise.
// max_output_tokens belongs to the Responses API and best_of to other requests, and the gateway proxies neither; on a chat completion vLLM ignores both.
var outputLimitFields = []string{"max_completion_tokens", fieldMaxTokens}

// capOutput holds the request to its policy's output cap, or answers the refusal and returns false.
//
// It rewrites the body even when nothing in it changes.
// The rewrite leaves one copy of each name, so an engine whose parser keeps the first of two reads the value that was checked here.
// It runs before admission, so a request that waits is charged for the body it keeps.
func (s *Server) capOutput(w http.ResponseWriter, r *http.Request, tenant string, policy *platformv1.GPUQuotaPolicy, meta *RequestMeta) bool {
	limit := int(policy.Spec.MaxOutputTokens)
	if limit <= 0 {
		return true
	}
	var refusal error
	err := rewritePriority(r, func(fields map[string]json.RawMessage) { refusal = boundOutput(fields, limit, meta.Choices) })
	if err == nil {
		err = refusal
	}
	if err != nil {
		// The model has not been resolved yet, so its name is not a label value (unresolvedModelLabel).
		requests.WithLabelValues(tenant, unresolvedModelLabel, strconv.Itoa(http.StatusBadRequest)).Inc()
		writeJSONErrorCode(w, http.StatusBadRequest, codeOutputLimit, err.Error())
		return false
	}
	meta.BodyBytes = r.ContentLength
	return true
}

// boundOutput checks a body's output limits against limit, which its choices share, and gives a body without one the most it may have.
//
// Only a plain whole number is accepted.
// vLLM also takes "5", 5.0 and true, and another engine may round or refuse them, so the gateway cannot say what such a limit will be.
// No message repeats the caller's value, which can be as long as the body.
func boundOutput(fields map[string]json.RawMessage, limit, choices int) error {
	if choices < 1 {
		return fmt.Errorf("n must be a whole number of at least 1, because the tenant's policy caps the output of one request at %d tokens", limit)
	}
	each := int64(limit / choices)
	if each < 1 {
		return fmt.Errorf("n asks for more completions than the %d output tokens the tenant's policy allows one request", limit)
	}
	asked := int64(0)
	for _, name := range outputLimitFields {
		raw, ok := fields[name]
		// The engine reads null as a field that was not sent.
		if !ok || string(raw) == jsonNull {
			continue
		}
		v, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil || v < 1 || v > each {
			return fmt.Errorf("%s must be a whole number from 1 to %d: the tenant's policy caps the output of one request at %d tokens, and this one asks for %d completion(s)",
				name, each, limit, choices)
		}
		asked = max(asked, v)
	}
	if asked == 0 {
		asked = each
	}
	// Written beside max_completion_tokens too, so an engine that knows only the older name is not left without a limit.
	if raw, ok := fields[fieldMaxTokens]; !ok || string(raw) == jsonNull {
		fields[fieldMaxTokens] = json.RawMessage(strconv.FormatInt(asked, 10))
	}
	return nil
}

// openCap is the most requests tenant may have open: the smaller of the flag's cap and the policy's, or zero when neither sets one.
func (s *Server) openCap(tenant string, policy *platformv1.GPUQuotaPolicy) int {
	byFlag, byPolicy := s.inflightLimits.For(tenant), int(policy.Spec.MaxOpenRequests)
	if byFlag <= 0 || byPolicy <= 0 {
		return max(byFlag, byPolicy)
	}
	return min(byFlag, byPolicy)
}

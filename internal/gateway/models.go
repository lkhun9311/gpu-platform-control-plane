package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// ModelsPath lists the models a key's tenant can send a chat completion to, in the OpenAI API's shape.
const ModelsPath = "/v1/models"

type modelList struct {
	Object string      `json:"object"`
	Data   []modelItem `json:"data"`
}

// modelItem is one model of the list.
// The API's created field is left out, because a deployment's age is not its model's.
// OwnedBy is the tenant the key belongs to, so a caller that keeps several tenants' keys can tell that it used the right one.
type modelItem struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`
}

// tenantOfKey resolves the request's key, or answers the request itself and returns false.
func (s *Server) tenantOfKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	tenant, ok, err := s.resolveTenant(r.Context(), r)
	if err != nil {
		writeJSONErrorCode(w, http.StatusServiceUnavailable, "key_store_unavailable", "the api-keys secret could not be read")
		return "", false
	}
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="gateway"`)
		writeJSONErrorCode(w, http.StatusUnauthorized, "unauthorized", "a valid API key is required")
		return "", false
	}
	return tenant, true
}

// modelsHandler answers GET ModelsPath for the tenant whose key the request carries.
// It spends no token of the tenant's rate limit, because it reads the gateway's own cache and asks no engine.
func (s *Server) modelsHandler(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.tenantOfKey(w, r)
	if !ok {
		return
	}
	policy, err := s.policyForTenant(r.Context(), tenant)
	if errors.Is(err, ErrNoPolicy) {
		writeJSONError(w, http.StatusForbidden, "no quota policy names this tenant")
		return
	}
	var items []modelItem
	if err == nil {
		items, err = s.modelsOf(r.Context(), policy)
	}
	if err != nil {
		log.FromContext(r.Context()).Error(err, "cannot list the tenant's models")
		writeJSONError(w, http.StatusBadGateway, "the tenant's models could not be read")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(modelList{Object: "list", Data: items})
}

// modelsOf lists the models the tenant's policy reaches, by name.
//
// Each name is resolved as a chat completion would resolve it, so the list never offers a model that a request is refused for.
// That is also what keeps other tenants' models out when a policy names no namespace, because backendsFor refuses such a policy.
func (s *Server) modelsOf(ctx context.Context, policy *platformv1.GPUQuotaPolicy) ([]modelItem, error) {
	items := []modelItem{}
	var list platformv1.InferenceDeploymentList
	if err := s.Client.List(ctx, &list, client.InNamespace(policy.Spec.TargetNamespace)); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for i := range list.Items {
		name := backendRefOf(&list.Items[i]).Model
		// A request must name a model, so an empty name is one nobody can call.
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		refs, err := s.backendsFor(ctx, policy, name)
		if errors.Is(err, ErrNoRoute) || errors.Is(err, errTLSRequired) {
			continue
		}
		if err != nil {
			return nil, err
		}
		// A chat to such a model is refused until its deployment changes.
		if s.singleGatewayFeature(refs) != "" {
			continue
		}
		items = append(items, modelItem{ID: name, Object: "model", OwnedBy: policy.Spec.Tenant})
	}
	slices.SortFunc(items, func(a, b modelItem) int { return strings.Compare(a.ID, b.ID) })
	return items, nil
}

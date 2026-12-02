package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/cubeplexai/cubepod/api/v1alpha1"
)

// UpsertPodBox creates or updates a PodBox Custom Resource in the Kubernetes APIServer.
// It issues a POST to /apis/cubepod.io/v1alpha1/namespaces/{ns}/podboxes.
// If the APIServer returns 409 Conflict (AlreadyExists), it retrieves the existing object's
// metadata.resourceVersion, then issues a PUT to /apis/cubepod.io/v1alpha1/namespaces/{ns}/podboxes/{name}
// and a PUT to .../status.
// If the APIServer returns 404 NotFound because the CRD is not installed, it gracefully logs and returns nil.
func (c *RESTKubeClient) UpsertPodBox(ctx context.Context, box v1alpha1.PodBox) error {
	ns := c.resolveNamespace(box.Metadata.Namespace)
	box.Metadata.Namespace = ns
	name := box.Metadata.Name
	if name == "" {
		return fmt.Errorf("PodBox metadata.name is required")
	}
	if box.APIVersion == "" {
		box.APIVersion = "cubepod.io/v1alpha1"
	}
	if box.Kind == "" {
		box.Kind = "PodBox"
	}

	if box.Metadata.ResourceVersion != "" {
		putURL := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podboxes/%s", c.baseURL, ns, name)
		putPayload, err := json.Marshal(box)
		if err != nil {
			return fmt.Errorf("failed to marshal PodBox JSON for update: %w", err)
		}
		putResp, err := c.doRequest(ctx, http.MethodPut, putURL, bytes.NewReader(putPayload))
		if err != nil {
			return fmt.Errorf("UpsertPodBox PUT failed: %w", err)
		}
		defer putResp.Body.Close()
		if putResp.StatusCode == http.StatusOK || putResp.StatusCode == http.StatusCreated {
			var updatedBox v1alpha1.PodBox
			if err := json.NewDecoder(putResp.Body).Decode(&updatedBox); err == nil && updatedBox.Metadata.ResourceVersion != "" {
				box.Metadata.ResourceVersion = updatedBox.Metadata.ResourceVersion
			}
			return c.putPodBoxStatus(ctx, ns, name, box)
		}
		if putResp.StatusCode != http.StatusConflict && putResp.StatusCode != http.StatusNotFound {
			putBody, _ := io.ReadAll(putResp.Body)
			return fmt.Errorf("UpsertPodBox PUT failed: status %d (%s)", putResp.StatusCode, string(putBody))
		}
		// Fall through to POST/GET+PUT path on 404 or stale ResourceVersion 409.
		if putResp.StatusCode == http.StatusNotFound {
			box.Metadata.ResourceVersion = ""
		}
	}

	url := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podboxes", c.baseURL, ns)
	payload, err := json.Marshal(box)
	if err != nil {
		return fmt.Errorf("failed to marshal PodBox JSON: %w", err)
	}

	resp, err := c.doRequest(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("UpsertPodBox POST failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		slog.Debug("CRD cubepod.io/v1alpha1 not installed on APIServer; skipping PodBox persistence",
			"namespace", ns, "name", name)
		return nil
	}

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		var createdBox v1alpha1.PodBox
		if err := json.NewDecoder(resp.Body).Decode(&createdBox); err == nil && createdBox.Metadata.ResourceVersion != "" {
			box.Metadata.ResourceVersion = createdBox.Metadata.ResourceVersion
		}
		return c.putPodBoxStatus(ctx, ns, name, box)
	}

	if resp.StatusCode == http.StatusConflict {
		// 409 Conflict: GET existing metadata.resourceVersion, then PUT object and PUT .../status
		existing, err := c.GetPodBox(ctx, ns, name)
		if err != nil {
			return fmt.Errorf("failed to get existing PodBox on conflict: %w", err)
		}

		box.Metadata.ResourceVersion = existing.Metadata.ResourceVersion

		putURL := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podboxes/%s", c.baseURL, ns, name)
		putPayload, err := json.Marshal(box)
		if err != nil {
			return fmt.Errorf("failed to marshal PodBox JSON for update: %w", err)
		}

		putResp, err := c.doRequest(ctx, http.MethodPut, putURL, bytes.NewReader(putPayload))
		if err != nil {
			return fmt.Errorf("UpsertPodBox PUT failed: %w", err)
		}
		defer putResp.Body.Close()

		if putResp.StatusCode != http.StatusOK && putResp.StatusCode != http.StatusCreated {
			putBody, _ := io.ReadAll(putResp.Body)
			return fmt.Errorf("UpsertPodBox PUT failed: status %d (%s)", putResp.StatusCode, string(putBody))
		}

		// Read updated resourceVersion from PUT response if present
		var updatedBox v1alpha1.PodBox
		if err := json.NewDecoder(putResp.Body).Decode(&updatedBox); err == nil && updatedBox.Metadata.ResourceVersion != "" {
			box.Metadata.ResourceVersion = updatedBox.Metadata.ResourceVersion
		}

		return c.putPodBoxStatus(ctx, ns, name, box)
	}

	body, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("UpsertPodBox failed: status %d (%s)", resp.StatusCode, string(body))
}

func (c *RESTKubeClient) putPodBoxStatus(ctx context.Context, ns, name string, box v1alpha1.PodBox) error {
	statusURL := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podboxes/%s/status", c.baseURL, ns, name)
	statusPayload, err := json.Marshal(box)
	if err != nil {
		return fmt.Errorf("failed to marshal PodBox JSON for status update: %w", err)
	}

	statusResp, err := c.doRequest(ctx, http.MethodPut, statusURL, bytes.NewReader(statusPayload))
	if err != nil {
		return fmt.Errorf("UpsertPodBox PUT status failed: %w", err)
	}
	defer statusResp.Body.Close()

	if statusResp.StatusCode != http.StatusOK && statusResp.StatusCode != http.StatusCreated {
		statusBody, _ := io.ReadAll(statusResp.Body)
		return fmt.Errorf("UpsertPodBox PUT status failed: status %d (%s)", statusResp.StatusCode, string(statusBody))
	}

	return nil
}

// UpdatePodBoxStatus updates only the /status subresource of a PodBox without
// modifying Spec or Metadata. On 409 Conflict it returns ErrCASConflict instead
// of force-overwriting concurrent mutations.
func (c *RESTKubeClient) UpdatePodBoxStatus(ctx context.Context, box v1alpha1.PodBox) error {
	ns := c.resolveNamespace(box.Metadata.Namespace)
	box.Metadata.Namespace = ns
	name := box.Metadata.Name
	if name == "" {
		return fmt.Errorf("PodBox metadata.name is required")
	}
	if box.APIVersion == "" {
		box.APIVersion = "cubepod.io/v1alpha1"
	}
	if box.Kind == "" {
		box.Kind = "PodBox"
	}

	statusURL := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podboxes/%s/status", c.baseURL, ns, name)
	statusPayload, err := json.Marshal(box)
	if err != nil {
		return fmt.Errorf("failed to marshal PodBox JSON for status update: %w", err)
	}

	statusResp, err := c.doRequest(ctx, http.MethodPut, statusURL, bytes.NewReader(statusPayload))
	if err != nil {
		return fmt.Errorf("UpdatePodBoxStatus PUT failed: %w", err)
	}
	defer statusResp.Body.Close()

	if statusResp.StatusCode == http.StatusConflict {
		statusBody, _ := io.ReadAll(statusResp.Body)
		return fmt.Errorf("%w: UpdatePodBoxStatus PUT status failed: status 409 (%s)", ErrCASConflict, string(statusBody))
	}
	if statusResp.StatusCode != http.StatusOK && statusResp.StatusCode != http.StatusCreated {
		statusBody, _ := io.ReadAll(statusResp.Body)
		return fmt.Errorf("UpdatePodBoxStatus PUT status failed: status %d (%s)", statusResp.StatusCode, string(statusBody))
	}

	return nil
}

// GetPodBox retrieves a PodBox Custom Resource by namespace and name.
func (c *RESTKubeClient) GetPodBox(ctx context.Context, namespace, name string) (*v1alpha1.PodBox, error) {
	ns := c.resolveNamespace(namespace)
	url := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podboxes/%s", c.baseURL, ns, name)

	resp, err := c.doRequest(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("GetPodBox request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("podbox %s/%s not found", ns, name)
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("GetPodBox failed: status %d (%s)", resp.StatusCode, string(body))
	}

	var box v1alpha1.PodBox
	if err := json.NewDecoder(resp.Body).Decode(&box); err != nil {
		return nil, fmt.Errorf("failed to decode PodBox: %w", err)
	}
	return &box, nil
}

// ListPodBoxes lists all PodBox Custom Resources in the given namespace.
func (c *RESTKubeClient) ListPodBoxes(ctx context.Context, namespace string) ([]v1alpha1.PodBox, error) {
	ns := c.resolveNamespace(namespace)
	url := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podboxes", c.baseURL, ns)

	resp, err := c.doRequest(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("ListPodBoxes request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return []v1alpha1.PodBox{}, nil
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("ListPodBoxes failed: status %d (%s)", resp.StatusCode, string(body))
	}

	var list v1alpha1.PodBoxList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, fmt.Errorf("failed to decode PodBoxList: %w", err)
	}
	if list.Items == nil {
		return []v1alpha1.PodBox{}, nil
	}
	return list.Items, nil
}

// DeletePodBox deletes a PodBox Custom Resource by namespace and name, ignoring 404 NotFound.
func (c *RESTKubeClient) DeletePodBox(ctx context.Context, namespace, name string) error {
	ns := c.resolveNamespace(namespace)
	url := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podboxes/%s", c.baseURL, ns, name)

	resp, err := c.doRequest(ctx, http.MethodDelete, url, nil)
	if err != nil {
		return fmt.Errorf("DeletePodBox request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted ||
		resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
		return nil
	}

	body, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("DeletePodBox failed: status %d (%s)", resp.StatusCode, string(body))
}

// UpsertPodWarmPool creates or updates a PodWarmPool Custom Resource in the Kubernetes APIServer.
func (c *RESTKubeClient) UpsertPodWarmPool(ctx context.Context, pool v1alpha1.PodWarmPool) error {
	ns := c.resolveNamespace(pool.Metadata.Namespace)
	pool.Metadata.Namespace = ns
	name := pool.Metadata.Name
	if name == "" {
		return fmt.Errorf("PodWarmPool metadata.name is required")
	}
	if pool.APIVersion == "" {
		pool.APIVersion = "cubepod.io/v1alpha1"
	}
	if pool.Kind == "" {
		pool.Kind = "PodWarmPool"
	}

	url := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podwarmpools", c.baseURL, ns)
	payload, err := json.Marshal(pool)
	if err != nil {
		return fmt.Errorf("failed to marshal PodWarmPool JSON: %w", err)
	}

	resp, err := c.doRequest(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("UpsertPodWarmPool POST failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		slog.Debug("CRD podwarmpools.cubepod.io not installed on APIServer; skipping PodWarmPool persistence",
			"namespace", ns, "name", name)
		return ErrCRDNotInstalled
	}

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		var created v1alpha1.PodWarmPool
		if err := json.NewDecoder(resp.Body).Decode(&created); err == nil && created.Metadata.ResourceVersion != "" {
			pool.Metadata.ResourceVersion = created.Metadata.ResourceVersion
		}

		statusURL := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podwarmpools/%s/status", c.baseURL, ns, name)
		statusPayload, err := json.Marshal(pool)
		if err != nil {
			return fmt.Errorf("failed to marshal PodWarmPool status JSON: %w", err)
		}
		statusResp, err := c.doRequest(ctx, http.MethodPut, statusURL, bytes.NewReader(statusPayload))
		if err != nil {
			return fmt.Errorf("UpsertPodWarmPool PUT status failed: %w", err)
		}
		defer statusResp.Body.Close()

		if statusResp.StatusCode >= 400 {
			body, _ := io.ReadAll(statusResp.Body)
			return fmt.Errorf("UpsertPodWarmPool PUT status failed: status %d (%s)", statusResp.StatusCode, string(body))
		}
		return nil
	}

	if resp.StatusCode == http.StatusConflict {
		existing, err := c.GetPodWarmPool(ctx, ns, name)
		if err != nil {
			return fmt.Errorf("UpsertPodWarmPool conflict resolution failed to GET existing object: %w", err)
		}
		pool.Metadata.ResourceVersion = existing.Metadata.ResourceVersion

		putURL := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podwarmpools/%s", c.baseURL, ns, name)
		putPayload, err := json.Marshal(pool)
		if err != nil {
			return fmt.Errorf("failed to marshal PodWarmPool for PUT: %w", err)
		}
		putResp, err := c.doRequest(ctx, http.MethodPut, putURL, bytes.NewReader(putPayload))
		if err != nil {
			return fmt.Errorf("UpsertPodWarmPool PUT failed: %w", err)
		}
		defer putResp.Body.Close()

		if putResp.StatusCode >= 400 {
			body, _ := io.ReadAll(putResp.Body)
			return fmt.Errorf("UpsertPodWarmPool PUT failed: status %d (%s)", putResp.StatusCode, string(body))
		}

		var updated v1alpha1.PodWarmPool
		if err := json.NewDecoder(putResp.Body).Decode(&updated); err == nil && updated.Metadata.ResourceVersion != "" {
			pool.Metadata.ResourceVersion = updated.Metadata.ResourceVersion
		}

		statusURL := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podwarmpools/%s/status", c.baseURL, ns, name)
		statusPayload, err := json.Marshal(pool)
		if err != nil {
			return fmt.Errorf("failed to marshal PodWarmPool for status update: %w", err)
		}
		statusResp, err := c.doRequest(ctx, http.MethodPut, statusURL, bytes.NewReader(statusPayload))
		if err != nil {
			return fmt.Errorf("UpsertPodWarmPool PUT status failed: %w", err)
		}
		defer statusResp.Body.Close()

		if statusResp.StatusCode >= 400 {
			body, _ := io.ReadAll(statusResp.Body)
			return fmt.Errorf("UpsertPodWarmPool PUT status failed: status %d (%s)", statusResp.StatusCode, string(body))
		}
		return nil
	}

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("UpsertPodWarmPool POST failed: status %d (%s)", resp.StatusCode, string(body))
	}

	return nil
}

// UpdatePodWarmPoolStatus updates only the status subresource of a PodWarmPool Custom Resource in the Kubernetes APIServer.
func (c *RESTKubeClient) UpdatePodWarmPoolStatus(ctx context.Context, namespace, name string, status v1alpha1.PodWarmPoolStatus) error {
	ns := c.resolveNamespace(namespace)
	existing, err := c.GetPodWarmPool(ctx, ns, name)
	if err != nil {
		return fmt.Errorf("UpdatePodWarmPoolStatus failed to get existing PodWarmPool: %w", err)
	}

	existing.Status = status
	statusURL := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podwarmpools/%s/status", c.baseURL, ns, name)
	statusPayload, err := json.Marshal(existing)
	if err != nil {
		return fmt.Errorf("failed to marshal PodWarmPool for status update: %w", err)
	}

	statusResp, err := c.doRequest(ctx, http.MethodPut, statusURL, bytes.NewReader(statusPayload))
	if err != nil {
		return fmt.Errorf("UpdatePodWarmPoolStatus PUT status failed: %w", err)
	}
	defer statusResp.Body.Close()

	if statusResp.StatusCode >= 400 {
		body, _ := io.ReadAll(statusResp.Body)
		return fmt.Errorf("UpdatePodWarmPoolStatus PUT status failed: status %d (%s)", statusResp.StatusCode, string(body))
	}

	return nil
}

// GetPodWarmPool retrieves a single PodWarmPool Custom Resource by namespace and name.
func (c *RESTKubeClient) GetPodWarmPool(ctx context.Context, namespace, name string) (*v1alpha1.PodWarmPool, error) {
	ns := c.resolveNamespace(namespace)
	url := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podwarmpools/%s", c.baseURL, ns, name)

	resp, err := c.doRequest(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("GetPodWarmPool GET failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("PodWarmPool %s/%s not found (404)", ns, name)
	}
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("GetPodWarmPool failed: status %d (%s)", resp.StatusCode, string(body))
	}

	var pool v1alpha1.PodWarmPool
	if err := json.NewDecoder(resp.Body).Decode(&pool); err != nil {
		return nil, fmt.Errorf("failed to decode PodWarmPool: %w", err)
	}
	return &pool, nil
}

// ListPodWarmPools retrieves all PodWarmPool Custom Resources in the given namespace.
func (c *RESTKubeClient) ListPodWarmPools(ctx context.Context, namespace string) ([]v1alpha1.PodWarmPool, error) {
	ns := c.resolveNamespace(namespace)
	url := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podwarmpools", c.baseURL, ns)

	resp, err := c.doRequest(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("ListPodWarmPools GET failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrCRDNotInstalled
	}
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("ListPodWarmPools failed: status %d (%s)", resp.StatusCode, string(body))
	}

	var list v1alpha1.PodWarmPoolList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, fmt.Errorf("failed to decode PodWarmPoolList: %w", err)
	}
	return list.Items, nil
}

// DeletePodWarmPool removes a PodWarmPool Custom Resource by namespace and name.
func (c *RESTKubeClient) DeletePodWarmPool(ctx context.Context, namespace, name string) error {
	ns := c.resolveNamespace(namespace)
	url := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podwarmpools/%s", c.baseURL, ns, name)

	resp, err := c.doRequest(ctx, http.MethodDelete, url, nil)
	if err != nil {
		return fmt.Errorf("DeletePodWarmPool DELETE failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted ||
		resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
		return nil
	}

	body, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("DeletePodWarmPool failed: status %d (%s)", resp.StatusCode, string(body))
}

// ListPodTemplates lists all PodTemplate Custom Resources in the given namespace.
func (c *RESTKubeClient) ListPodTemplates(ctx context.Context, namespace string) ([]v1alpha1.PodTemplate, error) {
	ns := c.resolveNamespace(namespace)
	url := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podtemplates", c.baseURL, ns)

	resp, err := c.doRequest(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("ListPodTemplates request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return []v1alpha1.PodTemplate{}, nil
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("ListPodTemplates failed: status %d (%s)", resp.StatusCode, string(body))
	}

	var list v1alpha1.PodTemplateList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, fmt.Errorf("failed to decode PodTemplateList: %w", err)
	}
	if list.Items == nil {
		return []v1alpha1.PodTemplate{}, nil
	}
	return list.Items, nil
}

// GetPodTemplate retrieves a PodTemplate Custom Resource by namespace and name.
func (c *RESTKubeClient) GetPodTemplate(ctx context.Context, namespace, name string) (*v1alpha1.PodTemplate, error) {
	ns := c.resolveNamespace(namespace)
	url := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podtemplates/%s", c.baseURL, ns, name)

	resp, err := c.doRequest(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("GetPodTemplate request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("podtemplate %s/%s not found", ns, name)
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("GetPodTemplate failed: status %d (%s)", resp.StatusCode, string(body))
	}

	var tpl v1alpha1.PodTemplate
	if err := json.NewDecoder(resp.Body).Decode(&tpl); err != nil {
		return nil, fmt.Errorf("failed to decode PodTemplate: %w", err)
	}
	return &tpl, nil
}

// CreatePodTemplate creates a PodTemplate Custom Resource in the Kubernetes APIServer.
func (c *RESTKubeClient) CreatePodTemplate(ctx context.Context, template v1alpha1.PodTemplate) error {
	ns := c.resolveNamespace(template.Metadata.Namespace)
	template.Metadata.Namespace = ns
	name := template.Metadata.Name
	if name == "" {
		return fmt.Errorf("PodTemplate metadata.name is required")
	}
	if template.APIVersion == "" {
		template.APIVersion = "cubepod.io/v1alpha1"
	}
	if template.Kind == "" {
		template.Kind = "PodTemplate"
	}

	url := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podtemplates", c.baseURL, ns)
	payload, err := json.Marshal(template)
	if err != nil {
		return fmt.Errorf("failed to marshal PodTemplate JSON: %w", err)
	}

	resp, err := c.doRequest(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("CreatePodTemplate POST failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		return nil
	}

	if resp.StatusCode == http.StatusConflict {
		return fmt.Errorf("podtemplate %s/%s already exists: status 409", ns, name)
	}

	body, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("CreatePodTemplate failed: status %d (%s)", resp.StatusCode, string(body))
}

// UpdatePodTemplate updates the spec and metadata of a PodTemplate Custom Resource.
func (c *RESTKubeClient) UpdatePodTemplate(ctx context.Context, template v1alpha1.PodTemplate) error {
	ns := c.resolveNamespace(template.Metadata.Namespace)
	name := template.Metadata.Name
	if name == "" {
		return fmt.Errorf("PodTemplate metadata.name is required")
	}

	existing, err := c.GetPodTemplate(ctx, ns, name)
	if err != nil {
		return fmt.Errorf("failed to get existing PodTemplate for update: %w", err)
	}
	template.Metadata.ResourceVersion = existing.Metadata.ResourceVersion
	if template.APIVersion == "" {
		template.APIVersion = "cubepod.io/v1alpha1"
	}
	if template.Kind == "" {
		template.Kind = "PodTemplate"
	}

	url := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podtemplates/%s", c.baseURL, ns, name)
	payload, err := json.Marshal(template)
	if err != nil {
		return fmt.Errorf("failed to marshal PodTemplate JSON: %w", err)
	}

	resp, err := c.doRequest(ctx, http.MethodPut, url, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("UpdatePodTemplate PUT failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		return nil
	}

	body, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("UpdatePodTemplate failed: status %d (%s)", resp.StatusCode, string(body))
}

// UpdatePodTemplateStatus updates the status subresource of a PodTemplate Custom Resource.
func (c *RESTKubeClient) UpdatePodTemplateStatus(ctx context.Context, template v1alpha1.PodTemplate) error {
	ns := c.resolveNamespace(template.Metadata.Namespace)
	name := template.Metadata.Name
	if name == "" {
		return fmt.Errorf("PodTemplate metadata.name is required")
	}

	existing, err := c.GetPodTemplate(ctx, ns, name)
	if err != nil {
		return fmt.Errorf("failed to get existing PodTemplate for status update: %w", err)
	}
	template.Metadata.ResourceVersion = existing.Metadata.ResourceVersion
	if template.APIVersion == "" {
		template.APIVersion = "cubepod.io/v1alpha1"
	}
	if template.Kind == "" {
		template.Kind = "PodTemplate"
	}

	statusURL := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podtemplates/%s/status", c.baseURL, ns, name)
	payload, err := json.Marshal(template)
	if err != nil {
		return fmt.Errorf("failed to marshal PodTemplate status JSON: %w", err)
	}

	resp, err := c.doRequest(ctx, http.MethodPut, statusURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("UpdatePodTemplateStatus PUT failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		return nil
	}

	body, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("UpdatePodTemplateStatus failed: status %d (%s)", resp.StatusCode, string(body))
}

// UpdatePodTemplateStatusCAS performs an optimistic-concurrency status update using template.Metadata.ResourceVersion.
// Returns ErrCASConflict if the APIServer rejects the PUT with 409 Conflict or 412 PreconditionFailed.
func (c *RESTKubeClient) UpdatePodTemplateStatusCAS(ctx context.Context, template v1alpha1.PodTemplate) (*v1alpha1.PodTemplate, error) {
	ns := c.resolveNamespace(template.Metadata.Namespace)
	name := template.Metadata.Name
	if name == "" {
		return nil, fmt.Errorf("PodTemplate metadata.name is required")
	}
	if template.Metadata.ResourceVersion == "" {
		return nil, fmt.Errorf("%w: PodTemplate %s/%s metadata.resourceVersion is required for CAS", ErrCASConflict, ns, name)
	}
	if template.APIVersion == "" {
		template.APIVersion = "cubepod.io/v1alpha1"
	}
	if template.Kind == "" {
		template.Kind = "PodTemplate"
	}
	template.Metadata.Namespace = ns

	statusURL := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podtemplates/%s/status", c.baseURL, ns, name)
	payload, err := json.Marshal(template)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal PodTemplate status JSON: %w", err)
	}

	resp, err := c.doRequest(ctx, http.MethodPut, statusURL, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("UpdatePodTemplateStatusCAS PUT failed: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		var updated v1alpha1.PodTemplate
		if len(body) > 0 && json.Unmarshal(body, &updated) == nil && updated.Metadata.Name != "" {
			return &updated, nil
		}
		cp := template
		return &cp, nil
	}
	if resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusPreconditionFailed {
		return nil, fmt.Errorf("%w: UpdatePodTemplateStatusCAS status %d (%s)", ErrCASConflict, resp.StatusCode, string(body))
	}
	return nil, fmt.Errorf("UpdatePodTemplateStatusCAS failed: status %d (%s)", resp.StatusCode, string(body))
}

// DeletePodTemplate deletes a PodTemplate Custom Resource by namespace and name, ignoring 404 NotFound.
func (c *RESTKubeClient) DeletePodTemplate(ctx context.Context, namespace, name string) error {
	ns := c.resolveNamespace(namespace)
	url := fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/podtemplates/%s", c.baseURL, ns, name)

	resp, err := c.doRequest(ctx, http.MethodDelete, url, nil)
	if err != nil {
		return fmt.Errorf("DeletePodTemplate request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted ||
		resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
		return nil
	}

	body, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("DeletePodTemplate failed: status %d (%s)", resp.StatusCode, string(body))
}

// CreateSecret creates a Kubernetes core/v1 Secret in the given namespace.
func (c *RESTKubeClient) CreateSecret(ctx context.Context, secret KubeSecret) error {
	ns := c.resolveNamespace(secret.Metadata.Namespace)
	secret.Metadata.Namespace = ns
	name := secret.Metadata.Name
	if name == "" {
		return fmt.Errorf("Secret metadata.name is required")
	}
	if secret.APIVersion == "" {
		secret.APIVersion = "v1"
	}
	if secret.Kind == "" {
		secret.Kind = "Secret"
	}

	reqURL := fmt.Sprintf("%s/api/v1/namespaces/%s/secrets", c.baseURL, ns)
	payload, err := json.Marshal(secret)
	if err != nil {
		return fmt.Errorf("failed to marshal Secret JSON: %w", err)
	}

	resp, err := c.doRequest(ctx, http.MethodPost, reqURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("CreateSecret POST failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		return nil
	}
	if resp.StatusCode == http.StatusConflict {
		return fmt.Errorf("secret %s/%s already exists: status 409", ns, name)
	}

	body, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("CreateSecret failed: status %d (%s)", resp.StatusCode, string(body))
}

// GetSecret retrieves a Kubernetes core/v1 Secret by namespace and name.
func (c *RESTKubeClient) GetSecret(ctx context.Context, namespace, name string) (*KubeSecret, error) {
	ns := c.resolveNamespace(namespace)
	reqURL := fmt.Sprintf("%s/api/v1/namespaces/%s/secrets/%s", c.baseURL, ns, name)

	resp, err := c.doRequest(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("GetSecret GET failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("secret %s/%s not found (404)", ns, name)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("GetSecret failed: status %d (%s)", resp.StatusCode, string(body))
	}

	var sec KubeSecret
	if err := json.NewDecoder(resp.Body).Decode(&sec); err != nil {
		return nil, fmt.Errorf("failed to decode Secret: %w", err)
	}
	return &sec, nil
}

// EnsureSecret creates or updates a Kubernetes core/v1 Secret in the given namespace.
func (c *RESTKubeClient) EnsureSecret(ctx context.Context, secret KubeSecret) error {
	ns := c.resolveNamespace(secret.Metadata.Namespace)
	secret.Metadata.Namespace = ns
	name := secret.Metadata.Name
	if name == "" {
		return fmt.Errorf("Secret metadata.name is required")
	}
	if secret.APIVersion == "" {
		secret.APIVersion = "v1"
	}
	if secret.Kind == "" {
		secret.Kind = "Secret"
	}

	reqURL := fmt.Sprintf("%s/api/v1/namespaces/%s/secrets", c.baseURL, ns)
	payload, err := json.Marshal(secret)
	if err != nil {
		return fmt.Errorf("failed to marshal Secret JSON: %w", err)
	}

	resp, err := c.doRequest(ctx, http.MethodPost, reqURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("EnsureSecret POST failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		return nil
	}
	if resp.StatusCode == http.StatusConflict {
		existing, getErr := c.GetSecret(ctx, ns, name)
		if getErr == nil && existing != nil && existing.Metadata.ResourceVersion != "" {
			secret.Metadata.ResourceVersion = existing.Metadata.ResourceVersion
		}
		putURL := fmt.Sprintf("%s/api/v1/namespaces/%s/secrets/%s", c.baseURL, ns, name)
		putPayload, err := json.Marshal(secret)
		if err != nil {
			return fmt.Errorf("failed to marshal Secret JSON for update: %w", err)
		}
		putResp, err := c.doRequest(ctx, http.MethodPut, putURL, bytes.NewReader(putPayload))
		if err != nil {
			return fmt.Errorf("EnsureSecret PUT failed: %w", err)
		}
		defer putResp.Body.Close()
		if putResp.StatusCode == http.StatusOK || putResp.StatusCode == http.StatusCreated {
			return nil
		}
		putBody, _ := io.ReadAll(putResp.Body)
		return fmt.Errorf("EnsureSecret PUT failed: status %d (%s)", putResp.StatusCode, string(putBody))
	}

	body, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("EnsureSecret failed: status %d (%s)", resp.StatusCode, string(body))
}

// ListSecrets queries Kubernetes core/v1 Secrets in the specified namespace matching optional labelSelector.
func (c *RESTKubeClient) ListSecrets(ctx context.Context, namespace string, labelSelector string) ([]KubeSecret, error) {
	ns := c.resolveNamespace(namespace)
	reqURL := fmt.Sprintf("%s/api/v1/namespaces/%s/secrets", c.baseURL, ns)
	if labelSelector != "" {
		reqURL += "?labelSelector=" + url.QueryEscape(labelSelector)
	}

	resp, err := c.doRequest(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("ListSecrets GET failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return []KubeSecret{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("ListSecrets failed: status %d (%s)", resp.StatusCode, string(body))
	}

	var list struct {
		Items []KubeSecret `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, fmt.Errorf("failed to decode SecretList: %w", err)
	}
	if list.Items == nil {
		return []KubeSecret{}, nil
	}
	return list.Items, nil
}

// DeleteSecret removes a Kubernetes core/v1 Secret by namespace and name, ignoring 404 NotFound.
func (c *RESTKubeClient) DeleteSecret(ctx context.Context, namespace, name string) error {
	ns := c.resolveNamespace(namespace)
	reqURL := fmt.Sprintf("%s/api/v1/namespaces/%s/secrets/%s", c.baseURL, ns, name)

	resp, err := c.doRequest(ctx, http.MethodDelete, reqURL, nil)
	if err != nil {
		return fmt.Errorf("DeleteSecret DELETE failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted ||
		resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
		return nil
	}

	body, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("DeleteSecret failed: status %d (%s)", resp.StatusCode, string(body))
}

// EnsureVolumeSnapshot creates a snapshot.storage.k8s.io/v1 VolumeSnapshot via POST.
// A 409 Conflict response is treated as idempotent success.
func (c *RESTKubeClient) EnsureVolumeSnapshot(ctx context.Context, snap VolumeSnapshot) error {
	ns := c.resolveNamespace(snap.Metadata.Namespace)
	snap.Metadata.Namespace = ns
	name := snap.Metadata.Name
	if name == "" {
		return fmt.Errorf("VolumeSnapshot metadata.name is required")
	}
	if snap.APIVersion == "" {
		snap.APIVersion = "snapshot.storage.k8s.io/v1"
	}
	if snap.Kind == "" {
		snap.Kind = "VolumeSnapshot"
	}

	reqURL := fmt.Sprintf("%s/apis/snapshot.storage.k8s.io/v1/namespaces/%s/volumesnapshots", c.baseURL, ns)
	payload, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("failed to marshal VolumeSnapshot JSON: %w", err)
	}

	resp, err := c.doRequest(ctx, http.MethodPost, reqURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("EnsureVolumeSnapshot POST failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusConflict {
		return nil
	}
	if resp.StatusCode == http.StatusNotFound {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("VolumeSnapshot %w: status 404 (%s)", ErrCRDNotInstalled, string(body))
	}

	body, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("EnsureVolumeSnapshot failed: status %d (%s)", resp.StatusCode, string(body))
}

// GetVolumeSnapshot retrieves a snapshot.storage.k8s.io/v1 VolumeSnapshot by namespace and name.
func (c *RESTKubeClient) GetVolumeSnapshot(ctx context.Context, namespace, name string) (*VolumeSnapshot, error) {
	ns := c.resolveNamespace(namespace)
	reqURL := fmt.Sprintf("%s/apis/snapshot.storage.k8s.io/v1/namespaces/%s/volumesnapshots/%s", c.baseURL, ns, name)

	resp, err := c.doRequest(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("GetVolumeSnapshot GET failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("volumesnapshot %s/%s not found (404)", ns, name)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("GetVolumeSnapshot failed: status %d (%s)", resp.StatusCode, string(body))
	}

	var snap VolumeSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		return nil, fmt.Errorf("failed to decode VolumeSnapshot: %w", err)
	}
	return &snap, nil
}

// WaitVolumeSnapshotReady polls a VolumeSnapshot until status.readyToUse is true or status.error is set.
func (c *RESTKubeClient) WaitVolumeSnapshotReady(ctx context.Context, namespace, name string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ns := c.resolveNamespace(namespace)
	timeout := c.pollTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}

	pollCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var backoff time.Duration
	for {
		snap, err := c.GetVolumeSnapshot(pollCtx, ns, name)
		if err == nil && snap != nil {
			if snap.Status.Error != nil && snap.Status.Error.Message != "" {
				return fmt.Errorf("volumesnapshot %s/%s failed: %s", ns, name, snap.Status.Error.Message)
			}
			if snap.Status.ReadyToUse != nil && *snap.Status.ReadyToUse {
				return nil
			}
		}

		backoff = c.nextPollBackoff(backoff)
		if !sleepWithContext(pollCtx, backoff) {
			return fmt.Errorf("timed out waiting for volumesnapshot %s/%s readyToUse (last err=%v)", ns, name, err)
		}
	}
}

// DeleteVolumeSnapshot removes a VolumeSnapshot by namespace and name, ignoring 404 NotFound.
func (c *RESTKubeClient) DeleteVolumeSnapshot(ctx context.Context, namespace, name string) error {
	ns := c.resolveNamespace(namespace)
	reqURL := fmt.Sprintf("%s/apis/snapshot.storage.k8s.io/v1/namespaces/%s/volumesnapshots/%s", c.baseURL, ns, name)

	resp, err := c.doRequest(ctx, http.MethodDelete, reqURL, nil)
	if err != nil {
		return fmt.Errorf("DeleteVolumeSnapshot DELETE failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted ||
		resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
		return nil
	}

	body, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("DeleteVolumeSnapshot failed: status %d (%s)", resp.StatusCode, string(body))
}

func (c *RESTKubeClient) sandboxWebhooksURL(ns string) string {
	return fmt.Sprintf("%s/apis/cubepod.io/v1alpha1/namespaces/%s/sandboxwebhooks", c.baseURL, ns)
}

func hasWebhookStatus(st v1alpha1.SandboxWebhookStatus) bool {
	return st.LastDeliveryTime != nil || st.ConsecutiveFailures != 0 || len(st.DeadLetters) > 0
}

// UpsertSandboxWebhook creates a SandboxWebhook Custom Resource (and sets initial /status if
// non-zero). On 409 Conflict it re-reads metadata.resourceVersion and PUTs only metadata/spec
// so concurrent /status writes (LastDeliveryTime, ConsecutiveFailures, DeadLetters) are never
// clobbered.
func (c *RESTKubeClient) UpsertSandboxWebhook(ctx context.Context, webhook v1alpha1.SandboxWebhook) error {
	ns := c.resolveNamespace(webhook.Metadata.Namespace)
	webhook.Metadata.Namespace = ns
	name := webhook.Metadata.Name
	if name == "" {
		return fmt.Errorf("SandboxWebhook metadata.name is required")
	}
	if webhook.APIVersion == "" {
		webhook.APIVersion = "cubepod.io/v1alpha1"
	}
	if webhook.Kind == "" {
		webhook.Kind = "SandboxWebhook"
	}

	createObj := webhook
	createObj.Metadata.ResourceVersion = ""
	payload, err := json.Marshal(createObj)
	if err != nil {
		return fmt.Errorf("failed to marshal SandboxWebhook JSON: %w", err)
	}
	resp, err := c.doRequest(ctx, http.MethodPost, c.sandboxWebhooksURL(ns), bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("UpsertSandboxWebhook POST failed: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
		var created v1alpha1.SandboxWebhook
		if err := json.NewDecoder(resp.Body).Decode(&created); err == nil && created.Metadata.ResourceVersion != "" {
			webhook.Metadata.ResourceVersion = created.Metadata.ResourceVersion
		}
		if hasWebhookStatus(webhook.Status) {
			return c.UpdateSandboxWebhookStatus(ctx, webhook)
		}
		return nil
	case http.StatusConflict:
		existing, err := c.GetSandboxWebhook(ctx, ns, name)
		if err != nil {
			return fmt.Errorf("failed to get existing SandboxWebhook on conflict: %w", err)
		}
		// Update metadata and spec only; preserve server /status by not PUTting .../status.
		specObj := webhook
		specObj.Metadata.ResourceVersion = existing.Metadata.ResourceVersion
		specObj.Status = existing.Status
		putPayload, err := json.Marshal(specObj)
		if err != nil {
			return fmt.Errorf("failed to marshal SandboxWebhook JSON for update: %w", err)
		}
		putResp, err := c.doRequest(ctx, http.MethodPut, c.sandboxWebhooksURL(ns)+"/"+name, bytes.NewReader(putPayload))
		if err != nil {
			return fmt.Errorf("UpsertSandboxWebhook PUT failed: %w", err)
		}
		defer putResp.Body.Close()
		if putResp.StatusCode == http.StatusConflict {
			return fmt.Errorf("UpsertSandboxWebhook PUT %s/%s: %w", ns, name, ErrCASConflict)
		}
		if putResp.StatusCode != http.StatusOK && putResp.StatusCode != http.StatusCreated {
			body, _ := io.ReadAll(putResp.Body)
			return fmt.Errorf("UpsertSandboxWebhook PUT failed: status %d (%s)", putResp.StatusCode, string(body))
		}
		return nil
	case http.StatusNotFound:
		return fmt.Errorf("UpsertSandboxWebhook %s/%s: %w (sandboxwebhooks.cubepod.io)", ns, name, ErrCRDNotInstalled)
	default:
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("UpsertSandboxWebhook failed: status %d (%s)", resp.StatusCode, string(body))
	}
}

// UpdateSandboxWebhookStatus PUTs the /status subresource of a SandboxWebhook. When
// metadata.resourceVersion is empty the latest version is fetched first (last-writer-wins);
// otherwise a 409 Conflict is reported as ErrCASConflict so callers can re-read and merge.
func (c *RESTKubeClient) UpdateSandboxWebhookStatus(ctx context.Context, webhook v1alpha1.SandboxWebhook) error {
	ns := c.resolveNamespace(webhook.Metadata.Namespace)
	webhook.Metadata.Namespace = ns
	name := webhook.Metadata.Name
	if name == "" {
		return fmt.Errorf("SandboxWebhook metadata.name is required")
	}
	if webhook.APIVersion == "" {
		webhook.APIVersion = "cubepod.io/v1alpha1"
	}
	if webhook.Kind == "" {
		webhook.Kind = "SandboxWebhook"
	}
	if webhook.Metadata.ResourceVersion == "" {
		existing, err := c.GetSandboxWebhook(ctx, ns, name)
		if err != nil {
			return fmt.Errorf("UpdateSandboxWebhookStatus failed to get existing SandboxWebhook: %w", err)
		}
		webhook.Metadata.ResourceVersion = existing.Metadata.ResourceVersion
	}
	payload, err := json.Marshal(webhook)
	if err != nil {
		return fmt.Errorf("failed to marshal SandboxWebhook for status update: %w", err)
	}
	resp, err := c.doRequest(ctx, http.MethodPut, c.sandboxWebhooksURL(ns)+"/"+name+"/status", bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("UpdateSandboxWebhookStatus PUT failed: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated:
		return nil
	case resp.StatusCode == http.StatusConflict:
		return fmt.Errorf("UpdateSandboxWebhookStatus %s/%s: %w", ns, name, ErrCASConflict)
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("UpdateSandboxWebhookStatus %s/%s: %w", ns, name, ErrKubeNotFound)
	default:
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("UpdateSandboxWebhookStatus failed: status %d (%s)", resp.StatusCode, string(body))
	}
}

// GetSandboxWebhook retrieves a SandboxWebhook Custom Resource, returning ErrKubeNotFound on 404.
func (c *RESTKubeClient) GetSandboxWebhook(ctx context.Context, namespace, name string) (*v1alpha1.SandboxWebhook, error) {
	ns := c.resolveNamespace(namespace)
	resp, err := c.doRequest(ctx, http.MethodGet, c.sandboxWebhooksURL(ns)+"/"+name, nil)
	if err != nil {
		return nil, fmt.Errorf("GetSandboxWebhook GET failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("SandboxWebhook %s/%s: %w", ns, name, ErrKubeNotFound)
	}
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("GetSandboxWebhook failed: status %d (%s)", resp.StatusCode, string(body))
	}
	var wh v1alpha1.SandboxWebhook
	if err := json.NewDecoder(resp.Body).Decode(&wh); err != nil {
		return nil, fmt.Errorf("failed to decode SandboxWebhook: %w", err)
	}
	return &wh, nil
}

// ListSandboxWebhooks lists SandboxWebhook Custom Resources matching an optional labelSelector.
func (c *RESTKubeClient) ListSandboxWebhooks(ctx context.Context, namespace string, labelSelector string) ([]v1alpha1.SandboxWebhook, error) {
	ns := c.resolveNamespace(namespace)
	reqURL := c.sandboxWebhooksURL(ns)
	if labelSelector != "" {
		reqURL += "?labelSelector=" + url.QueryEscape(labelSelector)
	}
	resp, err := c.doRequest(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("ListSandboxWebhooks GET failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("ListSandboxWebhooks: %w (sandboxwebhooks.cubepod.io)", ErrCRDNotInstalled)
	}
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("ListSandboxWebhooks failed: status %d (%s)", resp.StatusCode, string(body))
	}
	var list v1alpha1.SandboxWebhookList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, fmt.Errorf("failed to decode SandboxWebhookList: %w", err)
	}
	if list.Items == nil {
		return []v1alpha1.SandboxWebhook{}, nil
	}
	return list.Items, nil
}

// DeleteSandboxWebhook removes a SandboxWebhook Custom Resource, ignoring 404 NotFound.
func (c *RESTKubeClient) DeleteSandboxWebhook(ctx context.Context, namespace, name string) error {
	ns := c.resolveNamespace(namespace)
	resp, err := c.doRequest(ctx, http.MethodDelete, c.sandboxWebhooksURL(ns)+"/"+name, nil)
	if err != nil {
		return fmt.Errorf("DeleteSandboxWebhook DELETE failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted ||
		resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	body, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("DeleteSandboxWebhook failed: status %d (%s)", resp.StatusCode, string(body))
}

// CreateKubeEvent POSTs a core/v1 Event. A 409 AlreadyExists response returns an error
// wrapping ErrKubeAlreadyExists so deterministic event names deduplicate multi-replica emitters.
func (c *RESTKubeClient) CreateKubeEvent(ctx context.Context, event KubeEvent) error {
	ns := c.resolveNamespace(event.Metadata.Namespace)
	event.Metadata.Namespace = ns
	if event.Metadata.Name == "" {
		return fmt.Errorf("Event metadata.name is required")
	}
	if event.InvolvedObject.Namespace == "" {
		event.InvolvedObject.Namespace = ns
	}
	if event.APIVersion == "" {
		event.APIVersion = "v1"
	}
	if event.Kind == "" {
		event.Kind = "Event"
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("failed to marshal Event JSON: %w", err)
	}
	reqURL := fmt.Sprintf("%s/api/v1/namespaces/%s/events", c.baseURL, ns)
	resp, err := c.doRequest(ctx, http.MethodPost, reqURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("CreateKubeEvent POST failed: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusAccepted:
		return nil
	case http.StatusConflict:
		return fmt.Errorf("event %s/%s: %w", ns, event.Metadata.Name, ErrKubeAlreadyExists)
	default:
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("CreateKubeEvent failed: status %d (%s)", resp.StatusCode, string(body))
	}
}

// ListKubeEvents lists core/v1 Events in namespace matching an optional labelSelector.
func (c *RESTKubeClient) ListKubeEvents(ctx context.Context, namespace string, labelSelector string) ([]KubeEvent, error) {
	ns := c.resolveNamespace(namespace)
	reqURL := fmt.Sprintf("%s/api/v1/namespaces/%s/events", c.baseURL, ns)
	if labelSelector != "" {
		reqURL += "?labelSelector=" + url.QueryEscape(labelSelector)
	}
	resp, err := c.doRequest(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("ListKubeEvents GET failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return []KubeEvent{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("ListKubeEvents failed: status %d (%s)", resp.StatusCode, string(body))
	}
	var list struct {
		Items []KubeEvent `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, fmt.Errorf("failed to decode EventList: %w", err)
	}
	if list.Items == nil {
		return []KubeEvent{}, nil
	}
	return list.Items, nil
}

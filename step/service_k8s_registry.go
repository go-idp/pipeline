package step

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// k8sImagePullSecretPrefix prefixes the deterministic Secret names created for
// private image registries. The suffix is derived from the registry host so
// multiple registries can coexist in the same namespace without colliding.
const k8sImagePullSecretPrefix = "eunomia-registry-"

// isKubernetesServiceType reports whether typ is a Kubernetes service type.
func isKubernetesServiceType(typ string) bool {
	return typ == ServiceTypeKubernetes || typ == "k8s"
}

// k8sRegistryAuthConfigured reports whether the service carries complete
// registry credentials that should be turned into an imagePullSecret.
func k8sRegistryAuthConfigured(service *Service) bool {
	if service == nil {
		return false
	}
	return service.ImageRegistry != "" &&
		service.ImageRegistryUsername != "" &&
		service.ImageRegistryPassword != ""
}

// k8sImagePullSecretName returns the deterministic Secret name for a registry
// host. The hash keeps it DNS-label safe and stable across deployments.
func k8sImagePullSecretName(registry string) string {
	sum := sha256.Sum256([]byte(normalizeRegistryHost(registry)))
	return k8sImagePullSecretPrefix + hex.EncodeToString(sum[:])[:8]
}

// k8sDockerConfigJSON renders a kubernetes.io/dockerconfigjson payload for the
// registry credentials. It reuses the same credential key candidates as the
// docker login path (raw value, normalized host, Docker Hub index).
func k8sDockerConfigJSON(registry, username, password string) ([]byte, error) {
	auth := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
	entry := map[string]string{
		"username": username,
		"password": password,
		"auth":     auth,
	}
	auths := map[string]any{}
	for _, key := range registryAuthKeys(registry) {
		if key == "" {
			continue
		}
		auths[key] = entry
	}
	if len(auths) == 0 {
		return nil, fmt.Errorf("image registry is empty")
	}
	return json.Marshal(map[string]any{"auths": auths})
}

// k8sDeployment is the subset of a Deployment needed by the command path:
// readiness waits and imagePullSecrets patching operate per name + namespace.
type k8sDeployment struct {
	Namespace string
	Name      string
}

// k8sDeploymentsFromObjects extracts the Deployments (apps group) from parsed
// manifest objects. Namespace falls back to fallbackNamespace when the manifest
// object does not declare one; an empty fallback leaves namespace empty so
// kubectl uses the current kubeconfig context.
func k8sDeploymentsFromObjects(objects []*unstructured.Unstructured, fallbackNamespace string) []k8sDeployment {
	deployments := make([]k8sDeployment, 0, len(objects))
	seen := map[string]struct{}{}
	for _, object := range objects {
		if object == nil {
			continue
		}
		if object.GetKind() != "Deployment" || object.GroupVersionKind().Group != "apps" {
			continue
		}
		namespace := object.GetNamespace()
		if namespace == "" {
			namespace = fallbackNamespace
		}
		key := namespace + "\x00" + object.GetName()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		deployments = append(deployments, k8sDeployment{
			Namespace: namespace,
			Name:      object.GetName(),
		})
	}
	return deployments
}

// k8sInjectImagePullSecrets adds secretName to every Deployment's pod template
// imagePullSecrets, preserving existing entries and avoiding duplicates. It
// mutates the parsed objects only; the original manifest saved by the user is
// untouched.
func k8sInjectImagePullSecrets(objects []*unstructured.Unstructured, fallbackNamespace, secretName string) error {
	for _, object := range objects {
		if object == nil {
			continue
		}
		if object.GetKind() != "Deployment" || object.GroupVersionKind().Group != "apps" {
			continue
		}
		namespace := object.GetNamespace()
		if namespace == "" {
			namespace = fallbackNamespace
		}

		current, found, err := unstructured.NestedSlice(object.Object, "spec", "template", "spec", "imagePullSecrets")
		if err != nil {
			return fmt.Errorf("failed to read imagePullSecrets of deployment %s/%s: %s", namespace, object.GetName(), err)
		}
		if found {
			exists := false
			for _, item := range current {
				entry, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if name, _ := entry["name"].(string); name == secretName {
					exists = true
					break
				}
			}
			if exists {
				continue
			}
		}

		next := append(current, map[string]any{"name": secretName})
		if err := unstructured.SetNestedSlice(object.Object, next, "spec", "template", "spec", "imagePullSecrets"); err != nil {
			return fmt.Errorf("failed to add imagePullSecrets to deployment %s/%s: %s", namespace, object.GetName(), err)
		}
	}
	return nil
}

// applyK8sRegistrySecret creates or updates the docker-registry Secret in the
// given namespace with server-side apply. The Secret only contains data derived
// from the service credentials and is never logged.
func (s *Step) applyK8sRegistrySecret(ctx context.Context, dynClient dynamic.Interface, namespace, secretName string, dockerConfigJSON []byte) error {
	if namespace == "" {
		return fmt.Errorf("cannot create image pull secret %s without a namespace", secretName)
	}
	secret := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      secretName,
			"namespace": namespace,
		},
		"type": "kubernetes.io/dockerconfigjson",
		"data": map[string]any{
			".dockerconfigjson": base64.StdEncoding.EncodeToString(dockerConfigJSON),
		},
	}}
	payload, err := json.Marshal(secret.Object)
	if err != nil {
		return fmt.Errorf("failed to encode image pull secret %s/%s: %s", namespace, secretName, err)
	}
	force := true
	if _, err := dynClient.Resource(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}).Namespace(namespace).Patch(
		ctx,
		secretName,
		types.ApplyPatchType,
		payload,
		metav1.PatchOptions{
			FieldManager: "pipeline",
			Force:        &force,
		},
	); err != nil {
		return fmt.Errorf("failed to apply image pull secret %s/%s: %s", namespace, secretName, err)
	}
	s.serviceLogf("kubernetes: applied image pull secret %s/%s", namespace, secretName)
	return nil
}

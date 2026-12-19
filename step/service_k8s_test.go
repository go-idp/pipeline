package step

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
)

// testK8sMapper builds a RESTMapper covering v1 and apps/v1 resources.
func testK8sMapper() meta.RESTMapper {
	m := meta.NewDefaultRESTMapper([]schema.GroupVersion{
		{Group: "", Version: "v1"},
		{Group: "apps", Version: "v1"},
	})
	m.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Namespace"}, meta.RESTScopeRoot)
	m.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Service"}, meta.RESTScopeNamespace)
	m.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
	m.Add(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, meta.RESTScopeNamespace)
	return m
}

// applyRecordingClient builds a fake dynamic client whose "patch" reactor
// records every apply call (resource, namespace, name) and returns the
// decoded object. This avoids the fake tracker's strategic-merge-patch
// limitation on unstructured objects while still exercising the full
// k8sApply pipeline (decode -> mapping -> namespace scoping -> patch).
func applyRecordingClient() (*dynamicfake.FakeDynamicClient, *[]ktesting.PatchActionImpl) {
	dynClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	var actions []ktesting.PatchActionImpl

	dynClient.Fake.PrependReactor("patch", "*", func(action ktesting.Action) (bool, runtime.Object, error) {
		pa := action.(ktesting.PatchActionImpl)
		actions = append(actions, pa)

		obj, _, err := unstructured.UnstructuredJSONScheme.Decode(pa.GetPatch(), nil, nil)
		if err != nil {
			return true, nil, err
		}
		return true, obj, nil
	})

	return dynClient, &actions
}

func TestK8sApply_EndToEnd(t *testing.T) {
	s := &Step{
		Name: "deploy",
		Service: &Service{
			Type: "kubernetes",
			Config: `
apiVersion: v1
kind: Namespace
metadata:
  name: demo
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  replicas: 2
  selector:
    matchLabels:
      app: web
  template:
    metadata:
      labels:
        app: web
    spec:
      containers:
        - name: web
          image: nginx:alpine
---
apiVersion: v1
kind: Service
metadata:
  name: web
  namespace: demo
spec:
  selector:
    app: web
  ports:
    - port: 80
`,
		},
	}

	dynClient, actions := applyRecordingClient()
	applied, err := s.k8sApply(context.Background(), dynClient, testK8sMapper(), "default")
	if err != nil {
		t.Fatalf("k8sApply() error: %v", err)
	}

	if len(applied) != 3 {
		t.Fatalf("expected 3 applied resources, got %d", len(applied))
	}

	// cluster-scoped Namespace: applied without a namespace
	if applied[0].namespace != "" {
		t.Errorf("namespace object should be cluster-scoped, got %q", applied[0].namespace)
	}

	// namespaced object without namespace in the manifest defaults to the passed namespace
	if applied[1].namespace != "default" {
		t.Errorf("deployment namespace should default to 'default', got %q", applied[1].namespace)
	}

	// namespaced object with explicit namespace keeps it
	if applied[2].namespace != "demo" {
		t.Errorf("service namespace mismatch: got %q", applied[2].namespace)
	}

	// verify the patch actions carried the correct namespaces
	if len(*actions) != 3 {
		t.Fatalf("expected 3 patch actions, got %d", len(*actions))
	}
	if (*actions)[0].GetNamespace() != "" {
		t.Errorf("namespace patch should be cluster-scoped, got ns %q", (*actions)[0].GetNamespace())
	}
	if (*actions)[1].GetNamespace() != "default" {
		t.Errorf("deployment patch should target ns 'default', got %q", (*actions)[1].GetNamespace())
	}
	if (*actions)[2].GetNamespace() != "demo" {
		t.Errorf("service patch should target ns 'demo', got %q", (*actions)[2].GetNamespace())
	}
}

func TestK8sApply_ApplyTwiceIsIdempotent(t *testing.T) {
	manifest := `
apiVersion: v1
kind: ConfigMap
metadata:
  name: app-config
data:
  key: value
`

	s := &Step{Name: "deploy", Service: &Service{Type: "kubernetes", Config: manifest}}

	for i := 0; i < 2; i++ {
		dynClient, _ := applyRecordingClient()
		if _, err := s.k8sApply(context.Background(), dynClient, testK8sMapper(), "default"); err != nil {
			t.Fatalf("apply #%d should succeed (idempotent), error: %v", i+1, err)
		}
	}
}

func TestK8sApply_UnmappedKind(t *testing.T) {
	s := &Step{Name: "deploy", Service: &Service{
		Type: "kubernetes",
		Config: `
apiVersion: example.com/v1
kind: CustomResource
metadata:
  name: cr
`,
	}}

	dynClient, _ := applyRecordingClient()
	_, err := s.k8sApply(context.Background(), dynClient, testK8sMapper(), "default")
	if err == nil {
		t.Fatalf("expected error for unmapped kind")
	}
}

func TestK8sApply_NoObjects(t *testing.T) {
	s := &Step{Name: "deploy", Service: &Service{Type: "kubernetes", Config: "# just a comment"}}
	dynClient, _ := applyRecordingClient()

	_, err := s.k8sApply(context.Background(), dynClient, testK8sMapper(), "default")
	if err == nil {
		t.Fatalf("expected 'no k8s objects' error")
	}
}

func TestK8sApply_FieldManagerSet(t *testing.T) {
	s := &Step{Name: "deploy", Service: &Service{
		Type: "kubernetes",
		Config: `
apiVersion: v1
kind: ConfigMap
metadata:
  name: app-config
data:
  key: value
`,
	}}

	dynClient, actions := applyRecordingClient()
	if _, err := s.k8sApply(context.Background(), dynClient, testK8sMapper(), "default"); err != nil {
		t.Fatalf("k8sApply() error: %v", err)
	}

	if len(*actions) != 1 {
		t.Fatalf("expected 1 patch action, got %d", len(*actions))
	}
	opts := (*actions)[0].PatchOptions
	if opts.FieldManager != "pipeline" {
		t.Errorf("field manager mismatch: %q", opts.FieldManager)
	}
	if opts.Force == nil || !*opts.Force {
		t.Errorf("apply should be forced (server-side apply semantics)")
	}
}

func TestK8sApply_RegistryPullSecretInjected(t *testing.T) {
	manifest := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: demo
spec:
  template:
    spec:
      imagePullSecrets:
        - name: custom-secret
      containers:
        - name: web
          image: registry.example.com/app:1
`
	s := &Step{Service: &Service{
		Type:                  "kubernetes",
		Config:                manifest,
		ImageRegistry:         "https://registry.example.com/",
		ImageRegistryUsername: "deploy",
		ImageRegistryPassword: "s3cret",
	}}

	dynClient, actions := applyRecordingClient()
	if _, err := s.k8sApply(context.Background(), dynClient, testK8sMapper(), "default"); err != nil {
		t.Fatalf("k8sApply() error: %v", err)
	}
	if len(*actions) != 2 {
		t.Fatalf("expected secret + deployment patches, got %d actions", len(*actions))
	}
	if (*actions)[0].GetResource().Resource != "secrets" {
		t.Errorf("registry secret should be applied before the deployment, first action: %s", (*actions)[0].GetResource().Resource)
	}

	secretName := k8sImagePullSecretName(s.Service.ImageRegistry)
	var secretAction, deploymentAction *ktesting.PatchActionImpl
	for i := range *actions {
		action := &(*actions)[i]
		switch action.GetResource().Resource {
		case "secrets":
			secretAction = action
		case "deployments":
			deploymentAction = action
		}
	}
	if secretAction == nil {
		t.Fatalf("expected a secrets patch action")
	}
	if deploymentAction == nil {
		t.Fatalf("expected a deployments patch action")
	}
	if secretAction.GetNamespace() != "demo" || secretAction.GetName() != secretName {
		t.Errorf("secret target mismatch: got %s/%s, want demo/%s", secretAction.GetNamespace(), secretAction.GetName(), secretName)
	}
	if deploymentAction.GetNamespace() != "demo" || deploymentAction.GetName() != "web" {
		t.Errorf("deployment target mismatch: got %s/%s", deploymentAction.GetNamespace(), deploymentAction.GetName())
	}

	secretObj, _, err := unstructured.UnstructuredJSONScheme.Decode(secretAction.GetPatch(), nil, nil)
	if err != nil {
		t.Fatalf("failed to decode secret patch: %v", err)
	}
	secret, ok := secretObj.(*unstructured.Unstructured)
	if !ok {
		t.Fatalf("secret patch is not an unstructured object")
	}
	if secret.GetKind() != "Secret" || secret.GetNamespace() != "demo" {
		t.Errorf("secret metadata mismatch: kind=%q namespace=%q", secret.GetKind(), secret.GetNamespace())
	}
	if got, _ := secret.Object["type"].(string); got != "kubernetes.io/dockerconfigjson" {
		t.Errorf("secret type mismatch: got %q", got)
	}
	encoded, found, err := unstructured.NestedString(secret.Object, "data", ".dockerconfigjson")
	if err != nil || !found {
		t.Fatalf("secret data missing .dockerconfigjson (found=%v, err=%v)", found, err)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("invalid .dockerconfigjson base64: %v", err)
	}
	var config struct {
		Auths map[string]struct {
			Username string `json:"username"`
			Password string `json:"password"`
			Auth     string `json:"auth"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatalf("invalid .dockerconfigjson payload: %v", err)
	}
	entry, ok := config.Auths["registry.example.com"]
	if !ok {
		t.Fatalf("missing normalized registry auth entry, got keys: %+v", config.Auths)
	}
	if entry.Username != "deploy" || entry.Password != "s3cret" {
		t.Errorf("registry credential mismatch: got %q/%q", entry.Username, entry.Password)
	}
	if entry.Auth != base64.StdEncoding.EncodeToString([]byte("deploy:s3cret")) {
		t.Errorf("registry auth field mismatch: got %q", entry.Auth)
	}

	deploymentObj, _, err := unstructured.UnstructuredJSONScheme.Decode(deploymentAction.GetPatch(), nil, nil)
	if err != nil {
		t.Fatalf("failed to decode deployment patch: %v", err)
	}
	deployment, ok := deploymentObj.(*unstructured.Unstructured)
	if !ok {
		t.Fatalf("deployment patch is not an unstructured object")
	}
	items, found, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "imagePullSecrets")
	if err != nil || !found {
		t.Fatalf("deployment imagePullSecrets missing (found=%v, err=%v)", found, err)
	}
	var names []string
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if name, _ := entry["name"].(string); name != "" {
			names = append(names, name)
		}
	}
	wantNames := []string{"custom-secret", secretName}
	if !reflect.DeepEqual(names, wantNames) {
		t.Errorf("imagePullSecrets mismatch: got %v, want %v", names, wantNames)
	}
}

func TestK8sApply_NoRegistrySecretWithoutCompleteCredentials(t *testing.T) {
	manifest := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  template:
    spec:
      containers:
        - name: web
          image: registry.example.com/app:1
`
	s := &Step{Service: &Service{
		Type:                  "kubernetes",
		Config:                manifest,
		ImageRegistry:         "registry.example.com",
		ImageRegistryUsername: "deploy",
	}}

	dynClient, actions := applyRecordingClient()
	if _, err := s.k8sApply(context.Background(), dynClient, testK8sMapper(), "default"); err != nil {
		t.Fatalf("k8sApply() error: %v", err)
	}
	if len(*actions) != 1 {
		t.Fatalf("expected only the deployment patch, got %d actions", len(*actions))
	}
	if (*actions)[0].GetResource().Resource != "deployments" {
		t.Errorf("unexpected action for %s", (*actions)[0].GetResource().Resource)
	}
}

func TestK8sInjectImagePullSecrets_PreservesExistingAndDeduplicates(t *testing.T) {
	secretName := "eunomia-registry-test"
	objects, err := decodeK8sManifests(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  template:
    spec:
      imagePullSecrets:
        - name: custom-secret
        - name: ` + secretName + `
      containers:
        - name: web
          image: nginx:alpine
`)
	if err != nil {
		t.Fatalf("decodeK8sManifests() error: %v", err)
	}
	if err := k8sInjectImagePullSecrets(objects, "default", secretName); err != nil {
		t.Fatalf("k8sInjectImagePullSecrets() error: %v", err)
	}

	items, found, err := unstructured.NestedSlice(objects[0].Object, "spec", "template", "spec", "imagePullSecrets")
	if err != nil || !found {
		t.Fatalf("imagePullSecrets missing after injection (found=%v, err=%v)", found, err)
	}
	var names []string
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if name, _ := entry["name"].(string); name != "" {
			names = append(names, name)
		}
	}
	want := []string{"custom-secret", secretName}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("imagePullSecrets mismatch: got %v, want %v", names, want)
	}
}

package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	fakekube "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	authv1beta1 "open-cluster-management.io/managed-serviceaccount/apis/authentication/v1beta1"
	"open-cluster-management.io/managed-serviceaccount/pkg/common"
)

func TestReconcile(t *testing.T) {
	clusterName := "cluster1"
	msaName := "msa1"
	token1 := "token1"
	token2 := "token2"
	ca1 := "ca1"
	ca2 := "ca2"
	logger := klog.Background()
	ctrl.SetLogger(logger)

	now := time.Now()
	cases := []struct {
		name                   string
		msa                    *authv1beta1.ManagedServiceAccount
		sa                     *corev1.ServiceAccount
		secret                 *corev1.Secret
		spokeNamespace         string
		getError               error
		newToken               string
		isExistingTokenInvalid bool
		expectedError          string
		validateFunc           func(t *testing.T, hubClient client.Client, actions []clienttesting.Action)
	}{
		{
			name: "msa and sa both are not found",
			validateFunc: func(t *testing.T, hubClient client.Client, actions []clienttesting.Action) {
				assertActions(t, actions,
					"get", // get service account
				)
			},
		},
		{
			name:           "msa not found, sa is not created by msa agent, skip delete",
			spokeNamespace: clusterName,
			sa:             newServiceAccount(clusterName, msaName),
			validateFunc: func(t *testing.T, hubClient client.Client, actions []clienttesting.Action) {
				assertActions(t, actions,
					"get", // get service account
				)
			},
		},
		{
			name:           "msa not found, sa is created by msa agent, delete",
			spokeNamespace: clusterName,
			sa: newServiceAccountWithLabels(clusterName, msaName,
				map[string]string{
					common.LabelKeyIsManagedServiceAccount: "true",
				}),
			validateFunc: func(t *testing.T, hubClient client.Client, actions []clienttesting.Action) {
				assertActions(t, actions,
					"get",    // get service account
					"delete", // delete service account
				)
			},
		},
		{
			name:          "error to get msa",
			getError:      errors.New("internal error"),
			expectedError: "fail to get managed serviceaccount: internal error",
		},
		{
			name:     "create token",
			sa:       newServiceAccount(clusterName, msaName),
			msa:      newManagedServiceAccount(clusterName, msaName).build(),
			newToken: token1,
			validateFunc: func(t *testing.T, hubClient client.Client, actions []clienttesting.Action) {
				assertActions(t, actions, "create", // create serviceaccount
					"create", // create tokenrequest
				)

				assertToken(t, hubClient, clusterName, msaName, token1, ca1)
				assertMSAConditions(t, hubClient, clusterName, msaName, []metav1.Condition{
					{
						Type:   authv1beta1.ConditionTypeTokenReported,
						Status: metav1.ConditionTrue,
					},
					{
						Type:   authv1beta1.ConditionTypeSecretCreated,
						Status: metav1.ConditionTrue,
					},
				})
			},
		},
		{
			name:           "create token failed",
			sa:             newServiceAccount(clusterName, msaName),
			msa:            newManagedServiceAccount(clusterName, msaName).build(),
			newToken:       token1,
			spokeNamespace: "fail",
			expectedError:  "failed to sync token: failed to request token for service-account: failed to create token",
			validateFunc: func(t *testing.T, hubClient client.Client, actions []clienttesting.Action) {
				assertActions(t, actions, "create", // create serviceaccount
					"create", // create tokenrequest
				)
				assertMSAConditions(t, hubClient, clusterName, msaName, []metav1.Condition{
					{
						Type:   authv1beta1.ConditionTypeTokenReported,
						Status: metav1.ConditionFalse,
					},
				})
			},
		},
		{
			name:           "token exists",
			spokeNamespace: clusterName,
			sa:             newServiceAccount(clusterName, msaName),
			secret:         newSecret(clusterName, msaName, newFakeToken(clusterName, msaName), ca1),
			msa: newManagedServiceAccount(clusterName, msaName).
				withRotationValidity(500*time.Second).
				withTokenSecretRef(msaName, now.Add(300*time.Second), now).
				build(),
			newToken: newFakeToken(clusterName, msaName),
			validateFunc: func(t *testing.T, hubClient client.Client, actions []clienttesting.Action) {
				assertActions(t, actions, "create", // create serviceaccount
					"create", // create tokenreview
				)
				assertToken(t, hubClient, clusterName, msaName, newFakeToken(clusterName, msaName), ca1)
				assertMSAConditions(t, hubClient, clusterName, msaName, []metav1.Condition{
					{
						Type:   authv1beta1.ConditionTypeTokenReported,
						Status: metav1.ConditionTrue,
					},
					{
						Type:   authv1beta1.ConditionTypeSecretCreated,
						Status: metav1.ConditionTrue,
					},
				})
			},
		},
		{
			name:   "add secret created condition even secret exists",
			sa:     newServiceAccount(clusterName, msaName),
			secret: newSecret(clusterName, msaName, token1, ca1),
			msa: newManagedServiceAccount(clusterName, msaName).
				withRotationValidity(500 * time.Second).
				build(),
			newToken: token1,
			validateFunc: func(t *testing.T, hubClient client.Client, actions []clienttesting.Action) {
				assertActions(t, actions, "create", // create serviceaccount
					"create", // create tokenreview
				)
				assertToken(t, hubClient, clusterName, msaName, token1, ca1)
				assertMSAConditions(t, hubClient, clusterName, msaName, []metav1.Condition{
					{
						Type:   authv1beta1.ConditionTypeTokenReported,
						Status: metav1.ConditionTrue,
					},
					{
						Type:   authv1beta1.ConditionTypeSecretCreated,
						Status: metav1.ConditionTrue,
					},
				})
			},
		},
		{
			name:           "refresh expiring token",
			spokeNamespace: clusterName,
			sa:             newServiceAccount(clusterName, msaName),
			secret:         newSecret(clusterName, msaName, newFakeToken(clusterName, msaName), ca1),
			msa: newManagedServiceAccount(clusterName, msaName).
				withRotationValidity(500*time.Second).
				withTokenSecretRef(msaName, now.Add(10*time.Second), now.Add(-100*time.Second)).
				build(),
			newToken: token2,
			validateFunc: func(t *testing.T, hubClient client.Client, actions []clienttesting.Action) {
				assertActions(t, actions, "create", // create serviceaccount
					"create", // create tokenreview
				)
				assertToken(t, hubClient, clusterName, msaName, token2, ca1)
				assertMSAConditions(t, hubClient, clusterName, msaName, []metav1.Condition{
					{
						Type:   authv1beta1.ConditionTypeTokenReported,
						Status: metav1.ConditionTrue,
					},
				})
			},
		},
		{
			name:           "refresh invalid token",
			spokeNamespace: clusterName,
			sa:             newServiceAccount(clusterName, msaName),
			secret:         newSecret(clusterName, msaName, newFakeToken(clusterName, msaName), ca2),
			msa: newManagedServiceAccount(clusterName, msaName).
				withRotationValidity(500*time.Second).
				withTokenSecretRef(msaName, now.Add(300*time.Second), now).
				build(),
			newToken:               token1,
			isExistingTokenInvalid: true,
			validateFunc: func(t *testing.T, hubClient client.Client, actions []clienttesting.Action) {
				assertActions(t, actions, "create", // create serviceaccount
					"create", // create tokenreview
					"create", // create token
				)
				assertToken(t, hubClient, clusterName, msaName, token1, ca1)
				assertMSAConditions(t, hubClient, clusterName, msaName, []metav1.Condition{
					{
						Type:   authv1beta1.ConditionTypeTokenReported,
						Status: metav1.ConditionTrue,
					},
				})
			},
		},
		{
			name:           "refreshing token will preserve object metadata (annotations/labels)",
			sa:             newServiceAccount(clusterName, msaName),
			spokeNamespace: clusterName,
			secret: newSecret(clusterName, msaName, newFakeToken(clusterName, msaName), ca2, func(secret *corev1.Secret) {
				secret.ObjectMeta.Annotations["foo"] = "bar"
				secret.ObjectMeta.Labels["foo"] = "bar"
			}),
			msa: newManagedServiceAccount(clusterName, msaName).
				withRotationValidity(500*time.Second).
				withTokenSecretRef(msaName, now.Add(300*time.Second), now).
				build(),
			newToken:               token1,
			isExistingTokenInvalid: true,
			validateFunc: func(t *testing.T, hubClient client.Client, actions []clienttesting.Action) {
				secret := &corev1.Secret{}
				err := hubClient.Get(context.TODO(), types.NamespacedName{
					Namespace: clusterName,
					Name:      msaName,
				}, secret)
				assert.NoError(t, err)
				assert.Equal(t, secret.ObjectMeta.Annotations["foo"], "bar")
				assert.Equal(t, secret.ObjectMeta.Labels["foo"], "bar")
			},
		},
		{
			name:           "refreshing secret if sa namespace is changed",
			spokeNamespace: "new-namespace",
			sa:             newServiceAccount(clusterName, msaName),
			secret: newSecret(clusterName, msaName, newFakeToken(clusterName, msaName), ca2, func(secret *corev1.Secret) {
				secret.Labels = map[string]string{
					common.LabelKeyIsManagedServiceAccount:        "true",
					common.LabelKeyManagedServiceAccountNamespace: clusterName,
					common.LabelKeyManagedServiceAccountName:      msaName,
				}
			}),
			msa: newManagedServiceAccount(clusterName, msaName).
				withRotationValidity(500*time.Second).
				withTokenSecretRef(msaName, now.Add(300*time.Second), now).
				build(),
			newToken:               newFakeToken("new-namespace", msaName),
			isExistingTokenInvalid: true,
			validateFunc: func(t *testing.T, hubClient client.Client, actions []clienttesting.Action) {
				assertActions(t, actions, "create", // create serviceaccount
					"create", // create tokenrequest
				)
				assertToken(t, hubClient, clusterName, msaName, newFakeToken("new-namespace", msaName), ca1)
			},
		},
	}
	for _, c := range cases {

		t.Run(c.name, func(t *testing.T) {
			// create fake kube client of the managed cluster
			objs := []runtime.Object{}
			if c.sa != nil {
				objs = append(objs, c.sa)
			}
			fakeKubeClient := fakekube.NewSimpleClientset(objs...)
			fakeKubeClient.PrependReactor(
				"create",
				"serviceaccounts",
				func(action clienttesting.Action) (handled bool, ret runtime.Object, err error) {
					if action.GetSubresource() == "token" {
						if action.GetNamespace() == "fail" {
							return true, nil, errors.New("failed to create token")
						}
						return true, &authv1.TokenRequest{
							Status: authv1.TokenRequestStatus{
								Token:               c.newToken,
								ExpirationTimestamp: metav1.NewTime(time.Now().Add(500 * time.Second)),
							},
						}, nil
					}
					return false, nil, nil
				},
			)

			fakeKubeClient.PrependReactor(
				"create",
				"tokenreviews",
				func(action clienttesting.Action) (handled bool, ret runtime.Object, err error) {
					return true, &authv1.TokenReview{
						Status: authv1.TokenReviewStatus{
							Authenticated: !c.isExistingTokenInvalid,
						},
					}, nil
				},
			)

			// create fake client of the hub cluster
			testscheme := runtime.NewScheme()
			authv1beta1.AddToScheme(testscheme)
			corev1.AddToScheme(testscheme)
			var objects []client.Object
			if c.msa != nil {
				objects = append(objects, c.msa)
			}
			if c.secret != nil {
				objects = append(objects, c.secret)
			}

			hubClient := fake.NewClientBuilder().WithScheme(testscheme).WithObjects(objects...).
				WithStatusSubresource(objects...).Build()
			if c.getError != nil {
				hubClient = interceptor.NewClient(hubClient, interceptor.Funcs{
					Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
						return c.getError
					},
				})
			}
			reconciler := TokenReconciler{
				HubReader:         hubClient,
				SpokeNativeClient: fakeKubeClient,
				HubClient:         hubClient,
				SpokeClientConfig: &rest.Config{
					TLSClientConfig: rest.TLSClientConfig{
						CAData: []byte(ca1),
					},
				},
				SpokeNamespace: c.spokeNamespace,
			}

			_, err := reconciler.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{
				Name:      msaName,
				Namespace: clusterName,
			}})

			if len(c.expectedError) != 0 {
				assert.EqualError(t, err, c.expectedError)
			}
			if c.validateFunc != nil {
				c.validateFunc(t, hubClient, fakeKubeClient.Actions())
			}

		})
	}
}

func TestReconcileBeforeHubCacheSync(t *testing.T) {
	ctx := t.Context()
	msa := newManagedServiceAccount("cluster1", "msa1").withRotationValidity(time.Hour).build()
	request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(msa)}
	scheme := runtime.NewScheme()
	assert.NoError(t, authv1beta1.AddToScheme(scheme))
	assert.NoError(t, corev1.AddToScheme(scheme))
	hub := fake.NewClientBuilder().WithScheme(scheme).WithObjects(msa).WithStatusSubresource(msa).Build()

	// Keep cached reads frozen before the Secret creation and status update while writes reach the hub.
	stale := fake.NewClientBuilder().WithScheme(scheme).WithObjects(msa.DeepCopy()).Build()
	cachedClient := interceptor.NewClient(hub, interceptor.Funcs{
		Get: func(ctx context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			return stale.Get(ctx, key, obj, opts...)
		},
	})

	spoke := fakekube.NewSimpleClientset()
	token := newFakeToken(msa.Namespace, msa.Name)
	tokenRequests := 0
	spoke.PrependReactor("create", "serviceaccounts/token", func(clienttesting.Action) (bool, runtime.Object, error) {
		tokenRequests++
		return true, &authv1.TokenRequest{Status: authv1.TokenRequestStatus{
			Token:               token,
			ExpirationTimestamp: metav1.NewTime(time.Now().Add(time.Hour)),
		}}, nil
	})
	spoke.PrependReactor("create", "tokenreviews", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &authv1.TokenReview{Status: authv1.TokenReviewStatus{Authenticated: true}}, nil
	})
	reconciler := TokenReconciler{
		HubReader:         hub,
		HubClient:         cachedClient,
		SpokeNativeClient: spoke,
		SpokeNamespace:    msa.Namespace,
		SpokeClientConfig: &rest.Config{TLSClientConfig: rest.TLSClientConfig{CAData: []byte("ca")}},
	}

	_, err := reconciler.Reconcile(ctx, request)
	assert.NoError(t, err)
	before := &corev1.Secret{}
	assert.NoError(t, hub.Get(ctx, request.NamespacedName, before))
	assert.Equal(t, []byte(token), before.Data[corev1.ServiceAccountTokenKey])

	result, err := reconciler.Reconcile(ctx, request)
	assert.NoError(t, err)
	assert.Positive(t, result.RequeueAfter)
	assert.Equal(t, 1, tokenRequests)
	after := &corev1.Secret{}
	assert.NoError(t, hub.Get(ctx, request.NamespacedName, after))
	assert.Equal(t, before, after)
}

type managedServiceAccountBuilder struct {
	msa *authv1beta1.ManagedServiceAccount
}

func newManagedServiceAccount(namespace, name string) *managedServiceAccountBuilder {
	return &managedServiceAccountBuilder{
		msa: &authv1beta1.ManagedServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
		},
	}
}

func (b *managedServiceAccountBuilder) build() *authv1beta1.ManagedServiceAccount {
	return b.msa
}

func (b *managedServiceAccountBuilder) withRotationValidity(duration time.Duration) *managedServiceAccountBuilder {
	b.msa.Spec.Rotation.Validity = metav1.Duration{
		Duration: duration,
	}
	return b
}

func (b *managedServiceAccountBuilder) withTokenSecretRef(secretName string,
	expiration, lastRefresh time.Time) *managedServiceAccountBuilder {
	b.msa.Status.TokenSecretRef = &authv1beta1.SecretRef{
		Name:                 secretName,
		LastRefreshTimestamp: metav1.NewTime(lastRefresh),
	}
	timestamp := metav1.NewTime(expiration)
	b.msa.Status.ExpirationTimestamp = &timestamp
	return b
}

func newSecret(namespace, name, token, ca string, modifiers ...func(*corev1.Secret)) *corev1.Secret {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			Annotations: make(map[string]string),
			Labels:      make(map[string]string),
		},
		Data: map[string][]byte{},
	}
	if len(token) != 0 {
		secret.Data[corev1.ServiceAccountTokenKey] = []byte(token)
	}
	if len(ca) != 0 {
		secret.Data[corev1.ServiceAccountRootCAKey] = []byte(ca)
	}
	for _, modifier := range modifiers {
		modifier(secret)
	}
	return secret
}

func newServiceAccount(namespace, name string) *corev1.ServiceAccount {
	return &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
	}
}

func newServiceAccountWithLabels(namespace, name string, labels map[string]string) *corev1.ServiceAccount {
	return &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    labels,
		},
	}
}

func newServiceAccountWithSecret(namespace, name string, secretName string) *corev1.ServiceAccount {
	sa := newServiceAccount(namespace, name)
	sa.Secrets = []corev1.ObjectReference{
		{
			Name: secretName,
		},
	}
	return sa
}

// assertActions asserts the actual actions have the expected action verb
func assertActions(t *testing.T, actualActions []clienttesting.Action, expectedVerbs ...string) {
	if len(actualActions) != len(expectedVerbs) {
		t.Fatalf("expected %d call but got: %#v", len(expectedVerbs), actualActions)
	}
	for i, expected := range expectedVerbs {
		if actualActions[i].GetVerb() != expected {
			t.Errorf("expected %s action but got: %#v", expected, actualActions[i])
		}
	}
}

func assertToken(t *testing.T, client client.Client, secretNamespace, secretName, token, ca string) {
	secret := &corev1.Secret{}
	err := client.Get(context.TODO(), types.NamespacedName{
		Namespace: secretNamespace,
		Name:      secretName,
	}, secret)

	assert.NoError(t, err)
	tokenData, ok := secret.Data[corev1.ServiceAccountTokenKey]
	assert.True(t, ok, "token not exists in secret %s/%s", secretNamespace, secretName)
	assert.Equal(t, token, string(tokenData), "unexpected token")

	caData, ok := secret.Data[corev1.ServiceAccountRootCAKey]
	assert.True(t, ok, "ca not exists in secret %s/%s", secretNamespace, secretName)
	assert.Equal(t, ca, string(caData), "unexpected ca")
}

func assertMSAConditions(t *testing.T, client client.Client, msaNamespace, msaName string, expected []metav1.Condition) {
	msa := &authv1beta1.ManagedServiceAccount{}
	err := client.Get(context.TODO(), types.NamespacedName{
		Namespace: msaNamespace,
		Name:      msaName,
	}, msa)

	assert.NoError(t, err)
	for _, condition := range expected {
		assert.True(t, meta.IsStatusConditionPresentAndEqual(msa.Status.Conditions, condition.Type, condition.Status),
			"condition %q with status %v not found", condition.Type, condition.Status)
	}
}

func TestCheckTokenRefreshAfter(t *testing.T) {
	now := metav1.Time{Time: time.Date(2024, 1, 1, 1, 0, 0, 0, time.UTC)}
	cases := []struct {
		name                 string
		expiring             metav1.Time
		lastRefreshTimestamp metav1.Time
		expectedRequeueAfter time.Duration
	}{
		{
			name:                 "expired",
			expiring:             metav1.Time{Time: time.Date(2024, 1, 1, 0, 0, 10, 0, time.UTC)},
			lastRefreshTimestamp: metav1.Time{Time: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)},
			expectedRequeueAfter: 5 * time.Second,
		},
		{
			name:                 "not expired",
			expiring:             metav1.Time{Time: time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)},
			lastRefreshTimestamp: metav1.Time{Time: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)},
			expectedRequeueAfter: 7*time.Hour + 5*time.Second,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {

			ra := checkTokenRefreshAfter(now, c.expiring, c.lastRefreshTimestamp)
			if ra != c.expectedRequeueAfter {
				t.Errorf("expected %v but got %v", c.expectedRequeueAfter, ra)
			}

		})
	}
}

func TestCheckUserInToken(t *testing.T) {
	namespace := "cluster1"
	name := "msa1"

	cases := []struct {
		name          string
		token         string
		expectedMatch bool
		expectedError string
	}{
		{
			name:          "matching subject",
			token:         newFakeToken(namespace, name),
			expectedMatch: true,
		},
		{
			name:          "different namespace",
			token:         newFakeToken("new-namespace", name),
			expectedMatch: false,
		},
		{
			name:          "missing subject",
			token:         newFakeTokenWithClaims(map[string]interface{}{"iss": "https://kubernetes.default.svc"}),
			expectedMatch: false,
			expectedError: "sub claim not found in token claims",
		},
		{
			name:          "invalid token format",
			token:         "invalid-token",
			expectedMatch: false,
			expectedError: "invalid JWT token format",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			match, err := CheckUserInToken(namespace, name, c.token)

			assert.Equal(t, c.expectedMatch, match)
			if len(c.expectedError) == 0 {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, c.expectedError)
			}
		})
	}
}

// FakeTokenConfig configuration for generating test tokens
type FakeTokenConfig struct {
	Namespace      string
	ServiceAccount string
	Audience       []string
	Expiration     time.Time
	Issuer         string
	NestedClaims   bool // Whether to use new nested kubernetes.io structure
}

// DefaultFakeTokenConfig creates a default configuration with common values
func DefaultFakeTokenConfig(namespace, saName string) *FakeTokenConfig {
	return &FakeTokenConfig{
		Namespace:      namespace,
		ServiceAccount: saName,
		Audience:       []string{"https://kubernetes.default.svc"},
		Expiration:     time.Now().Add(1 * time.Hour),
		Issuer:         "https://kubernetes.default.svc",
		NestedClaims:   false,
	}
}

// newFakeToken generates a JWT token with fake claims
func newFakeToken(namespace, name string) string {
	payload := map[string]interface{}{
		"sub": serviceaccount.MakeUsername(namespace, name),
		"iat": int64(1600000000), // Fixed timestamp for deterministic tests
		"exp": "1779286676",
		"iss": "https://kubernetes.default.svc",
		"aud": "https://kubernetes.default.svc",
		"kubernetes.io": map[string]interface{}{
			"namespace": namespace,
			"serviceaccount": map[string]string{
				"name": name,
				"uid":  "fake-uid-1234",
			},
		},
	}

	return newFakeTokenWithClaims(payload)
}

func newFakeTokenWithClaims(payload map[string]interface{}) string {
	header := map[string]interface{}{
		"alg": "HS256",
		"typ": "JWT",
	}

	// Encode header and payload
	headerBytes, _ := json.Marshal(header)
	payloadBytes, _ := json.Marshal(payload)

	// Base64URL encode parts
	encodedHeader := base64.RawURLEncoding.EncodeToString(headerBytes)
	encodedPayload := base64.RawURLEncoding.EncodeToString(payloadBytes)

	// Create fake signature
	fakeSignature := "fake-signature"

	return fmt.Sprintf("%s.%s.%s",
		encodedHeader,
		encodedPayload,
		base64.RawURLEncoding.EncodeToString([]byte(fakeSignature)))
}

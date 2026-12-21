/*
Source code in this repository is covered by one of two licenses: (i) the
GNU General Public License (GPL) v3.0 (ii) the Bitwarden License v1.0. The
default license throughout the repository is GPL v3.0 unless the header
specifies another license. Bitwarden Licensed code is found only in the
/bitwarden_license directory.

GPL v3.0:
https://github.com/bitwarden/server/blob/main/LICENSE_GPL.txt

Bitwarden License v1.0:
https://github.com/bitwarden/server/blob/main/LICENSE_BITWARDEN.txt

No grant of any rights in the trademarks, service marks, or logos of Bitwarden is
made (except as may be necessary to comply with the notice requirements as
applicable), and use of any Bitwarden trademarks must comply with Bitwarden
Trademark Guidelines
<https://github.com/bitwarden/server/blob/main/TRADEMARK_GUIDELINES.md>.
*/

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	operatorsv1 "github.com/bitwarden/sm-kubernetes/api/v1"
)

const (
	LabelBwSecret       = "k8s.bitwarden.com/bw-secret"
	AnnotationSyncTime  = "k8s.bitwarden.com/sync-time"
	AnnotationCustomMap = "k8s.bitwarden.com/custom-map"
)

// appliedDataHashes maps a BitwardenSecret's types.NamespacedName to the SHA-256 of the K8s Secret
// data it last wrote, so out-of-band edits can be detected. It is kept in memory rather than in an
// annotation because a hash of a low-entropy secret value can be brute-forced. An empty map after a
// restart makes every BitwardenSecret do one full sync.
var appliedDataHashes sync.Map

// BitwardenSecretReconciler reconciles a BitwardenSecret object
type BitwardenSecretReconciler struct {
	client.Client
	Scheme                  *runtime.Scheme
	BitwardenClientFactory  BitwardenClientFactory
	StatePath               string
	RefreshIntervalSeconds  int
	SetK8sSecretAnnotations func(*operatorsv1.BitwardenSecret, *corev1.Secret) error
}

//+kubebuilder:rbac:groups=k8s.bitwarden.com,resources=bitwardensecrets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=k8s.bitwarden.com,resources=bitwardensecrets/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=k8s.bitwarden.com,resources=bitwardensecrets/finalizers,verbs=update
//+kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=secrets/status,verbs=get

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.15.0/pkg/reconcile
func (r *BitwardenSecretReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	bwSecret := &operatorsv1.BitwardenSecret{}

	err := r.Get(ctx, req.NamespacedName, bwSecret) //Try to get the Bitwarden Secret from the K8s api

	// Deleted Bitwarden Secret event.
	if err != nil {

		//Error was due to missing item
		if k8serrors.IsNotFound(err) {
			logger.Info(fmt.Sprintf("%s/%s was deleted.", req.NamespacedName.Namespace, req.Name))
			appliedDataHashes.Delete(req.NamespacedName)
			return ctrl.Result{}, nil
		}

		logger.Error(err, "Error looking up BitwardenSecret", "namespace", req.NamespacedName.Namespace, "name", req.Name)

		//Other lookup error
		return ctrl.Result{RequeueAfter: time.Duration(r.RefreshIntervalSeconds) * time.Second}, err
	}

	// Validate that useSecretNames and onlyMappedSecrets are not both enabled
	if bwSecret.Spec.UseSecretNames && bwSecret.Spec.OnlyMappedSecrets {
		err := fmt.Errorf("useSecretNames and onlyMappedSecrets cannot both be enabled; these options are mutually exclusive")
		logErr := r.LogError(logger, ctx, bwSecret, err, "Invalid BitwardenSecret configuration")
		return ctrl.Result{}, logErr
	}

	lastSync := bwSecret.Status.LastSuccessfulSyncTime
	generation := bwSecret.Generation

	// Bitwarden's delta only reports changes made in Bitwarden. If the K8s Secret is missing, the spec
	// changed since the last sync, or the Secret's data was edited, force a full sync to rebuild it.
	existingK8sSecret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: bwSecret.Spec.SecretName, Namespace: req.NamespacedName.Namespace}, existingK8sSecret); err != nil {
		if k8serrors.IsNotFound(err) {
			lastSync = metav1.Time{}
		}
	} else if bwSecret.Status.ObservedGeneration != generation || !matchesAppliedData(req.NamespacedName, existingK8sSecret.Data) {
		lastSync = metav1.Time{}
	}

	nextSync := lastSync.Time.Add(time.Duration(r.RefreshIntervalSeconds) * time.Second)

	if !lastSync.IsZero() && time.Now().UTC().Before(nextSync) {
		remaining := time.Until(nextSync)
		logger.Info(fmt.Sprintf("Skipping sync for %s/%s — last sync was %s, next sync in %s",
			req.NamespacedName.Namespace, req.Name, lastSync.Time.Format("15:04:05"), remaining.Round(time.Second)))
		return ctrl.Result{
			RequeueAfter: remaining,
		}, nil
	}

	message := fmt.Sprintf("Syncing  %s/%s", req.NamespacedName.Namespace, req.Name)
	logger.Info(message)

	//Need to retrieve the Bitwarden authorization token
	authK8sSecret := &corev1.Secret{}
	namespacedAuthK8sSecret := types.NamespacedName{
		Name:      bwSecret.Spec.AuthToken.SecretName,
		Namespace: req.NamespacedName.Namespace,
	}

	err = r.Get(ctx, namespacedAuthK8sSecret, authK8sSecret)

	if err != nil {
		logErr := r.LogError(logger, ctx, bwSecret, err, "Error pulling authorization token secret")

		return ctrl.Result{
			RequeueAfter: time.Duration(r.RefreshIntervalSeconds) * time.Second,
		}, logErr
	}

	data, ok := authK8sSecret.Data[bwSecret.Spec.AuthToken.SecretKey]
	if !ok || authK8sSecret.Data == nil {
		err := fmt.Errorf("auth token secret key %s not found in %s/%s", bwSecret.Spec.AuthToken.SecretKey, req.NamespacedName.Namespace, bwSecret.Spec.AuthToken.SecretName)
		logErr := r.LogError(logger, ctx, bwSecret, err, "Invalid authorization token secret")
		return ctrl.Result{RequeueAfter: time.Duration(r.RefreshIntervalSeconds) * time.Second}, logErr
	}
	authToken := string(data)
	orgId := bwSecret.Spec.OrganizationId

	//Get the secrets from the Bitwarden API based on lastSync and organizationId
	//This will also indicate if the Bitwarden secret needs to be refreshed
	refresh, secrets, err := r.PullSecretManagerSecretDeltas(logger, orgId, authToken, lastSync.Time, bwSecret.Spec.UseSecretNames, bwSecret.Spec.ProjectId)

	if err != nil {
		logErr := r.LogError(logger, ctx, bwSecret, err, fmt.Sprintf("Error pulling Secret Manager secrets from API => API: %s -- Identity: %s -- State: %s -- OrgId: %s ", r.BitwardenClientFactory.GetApiUrl(), r.BitwardenClientFactory.GetIdentityApiUrl(), r.StatePath, orgId))

		return ctrl.Result{
			RequeueAfter: time.Duration(r.RefreshIntervalSeconds) * time.Second,
		}, logErr
	}

	if refresh {
		//Get The Bitwarden Secret from the K8s api
		k8sSecret := &corev1.Secret{}

		namespacedK8sSecret := types.NamespacedName{
			Name:      bwSecret.Spec.SecretName,
			Namespace: req.NamespacedName.Namespace,
		}

		err = r.Get(ctx, namespacedK8sSecret, k8sSecret)

		//Bitwarden secret doesn't exist; need to create it
		if err != nil && k8serrors.IsNotFound(err) {
			k8sSecret = CreateK8sSecret(bwSecret)

			// Set up the controller reference; Handle any error
			if err := ctrl.SetControllerReference(bwSecret, k8sSecret, r.Scheme); err != nil {
				logError := r.LogError(logger, ctx, bwSecret, err, "Failed to set controller reference")
				return ctrl.Result{
					RequeueAfter: time.Duration(r.RefreshIntervalSeconds) * time.Second,
				}, logError
			}

			// Create the new Bitwarden Secret; Handle any error
			if err := r.Create(ctx, k8sSecret); err != nil {
				logError := r.LogError(logger, ctx, bwSecret, err, "Creation of K8s secret failed.")
				return ctrl.Result{
					RequeueAfter: time.Duration(r.RefreshIntervalSeconds) * time.Second,
				}, logError
			}

			r.Get(ctx, namespacedK8sSecret, k8sSecret) //Ensuring we have the latest version of the object.

		}

		secretDeepCopy := k8sSecret.DeepCopy() //Need a copy of the original

		if k8sSecret.ObjectMeta.Labels == nil {
			k8sSecret.ObjectMeta.Labels = map[string]string{}
		}
		k8sSecret.ObjectMeta.Labels[LabelBwSecret] = string(bwSecret.UID)

		ApplySecretMap(secrets, bwSecret, k8sSecret)

		err = r.SetK8sSecretAnnotations(bwSecret, k8sSecret)

		if err != nil {
			r.LogWarning(logger, ctx, bwSecret, err, fmt.Sprintf("Error setting annotations for  %s/%s", req.NamespacedName.Namespace, req.Name)) //Annotation failure is not critical. Log, but don't fail the process
		}

		secretPatch := client.MergeFrom(secretDeepCopy)
		err = r.Patch(ctx, k8sSecret, secretPatch)
		if err != nil {
			logError := r.LogError(logger, ctx, bwSecret, err, fmt.Sprintf("Failed to update  %s/%s", req.NamespacedName.Namespace, req.Name))
			return ctrl.Result{
				RequeueAfter: time.Duration(r.RefreshIntervalSeconds) * time.Second,
			}, logError
		}
		appliedDataHashes.Store(req.NamespacedName, hashSecretData(k8sSecret.Data))

		if logError := r.LogCompletion(logger, ctx, bwSecret, generation, fmt.Sprintf("Completed sync for %s/%s", req.NamespacedName.Namespace, req.Name)); logError != nil {
			return ctrl.Result{
				RequeueAfter: time.Duration(r.RefreshIntervalSeconds) * time.Second,
			}, logError
		}
	} else {
		logger.Info(fmt.Sprintf("No changes to %s/%s.  Skipping sync.", req.NamespacedName.Namespace, req.Name))
	}

	return ctrl.Result{
		RequeueAfter: time.Duration(r.RefreshIntervalSeconds) * time.Second,
	}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *BitwardenSecretReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.SetK8sSecretAnnotations == nil {
		r.SetK8sSecretAnnotations = SetK8sSecretAnnotations
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&operatorsv1.BitwardenSecret{}).
		Complete(r)
}

func (r *BitwardenSecretReconciler) LogWarning(logger logr.Logger, ctx context.Context, bwSecret *operatorsv1.BitwardenSecret, err error, message string) {
	logger.Error(err, message) // Log as warning or error
}

func (r *BitwardenSecretReconciler) LogError(logger logr.Logger, ctx context.Context, bwSecret *operatorsv1.BitwardenSecret, err error, message string) error {
	logger.Error(err, message)

	// Re-fetch to get the latest version before status update to avoid conflict errors
	if fetchErr := r.Get(ctx, types.NamespacedName{
		Name:      bwSecret.Name,
		Namespace: bwSecret.Namespace,
	}, bwSecret); fetchErr != nil {
		logger.Error(fetchErr, "Failed to re-fetch BitwardenSecret before status update")
		return fetchErr
	}

	errorCondition := metav1.Condition{
		Status:  metav1.ConditionFalse,
		Reason:  "ReconciliationFailed",
		Message: fmt.Sprintf("%s - %s", message, err.Error()),
		Type:    "FailedSync",
	}

	apimeta.SetStatusCondition(&bwSecret.Status.Conditions, errorCondition)
	if updateErr := r.Status().Update(ctx, bwSecret); updateErr != nil {
		logger.Error(updateErr, "Failed to update BitwardenSecret status")
		return updateErr
	}

	return err
}

// observedGeneration is the generation read at the start of the reconcile, not after the re-fetch below,
// so a spec change made during the sync is not marked as applied.
func (r *BitwardenSecretReconciler) LogCompletion(logger logr.Logger, ctx context.Context, bwSecret *operatorsv1.BitwardenSecret, observedGeneration int64, message string) error {
	logger.Info(message)

	// Re-fetch to get the latest version before status update to avoid conflict errors
	if err := r.Get(ctx, types.NamespacedName{
		Name:      bwSecret.Name,
		Namespace: bwSecret.Namespace,
	}, bwSecret); err != nil {
		logger.Error(err, "Failed to re-fetch BitwardenSecret before status update")
		return err
	}

	completeCondition := metav1.Condition{
		Status:  metav1.ConditionTrue,
		Reason:  "ReconciliationComplete",
		Message: message,
		Type:    "SuccessfulSync",
	}

	bwSecret.Status.LastSuccessfulSyncTime = metav1.Time{Time: time.Now().UTC()}
	bwSecret.Status.ObservedGeneration = observedGeneration

	apimeta.SetStatusCondition(&bwSecret.Status.Conditions, completeCondition)
	if updateErr := r.Status().Update(ctx, bwSecret); updateErr != nil {
		logger.Error(updateErr, "Failed to update BitwardenSecret status")
		return updateErr
	}

	return nil
}

// ValidateK8sSecretKeyName validates that a secret key name conforms to Kubernetes requirements.
// Kubernetes secret data keys must match the regex [-._a-zA-Z0-9]+
// See: https://kubernetes.io/docs/concepts/configuration/secret/#restriction-names-data
func ValidateK8sSecretKeyName(key string) error {
	if key == "" {
		return fmt.Errorf("secret key cannot be empty")
	}

	for i, char := range key {
		if !((char >= 'a' && char <= 'z') ||
			(char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') ||
			char == '-' ||
			char == '_' ||
			char == '.') {
			return fmt.Errorf("secret key '%s' contains invalid character '%c' at position %d (Kubernetes requires alphanumeric, '-', '_', or '.')", key, char, i)
		}
	}

	return nil
}

// ValidateSecretKeyName validates that a secret key name is POSIX-compliant.
// POSIX-compliant names are recommended for maximum compatibility with environment variables:
// - Must start with a letter (a-z, A-Z) or underscore (_)
// - Can only contain letters, digits (0-9), and underscores
// - Cannot be empty
func ValidateSecretKeyName(key string) error {
	if key == "" {
		return fmt.Errorf("secret key cannot be empty")
	}

	// Check first character
	firstChar := key[0]
	if !((firstChar >= 'a' && firstChar <= 'z') ||
		(firstChar >= 'A' && firstChar <= 'Z') ||
		firstChar == '_') {
		return fmt.Errorf("secret key '%s' must start with a letter or underscore", key)
	}

	// Check remaining characters
	for i, char := range key {
		if !((char >= 'a' && char <= 'z') ||
			(char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') ||
			char == '_') {
			return fmt.Errorf("secret key '%s' contains invalid character '%c' at position %d (only alphanumeric and underscore allowed)", key, char, i)
		}
	}

	return nil
}

// This function will determine if any secrets have been updated and return all secrets assigned to the machine account if so.
// First returned value is a boolean stating if something changed or not.
// The second returned value is a mapping of secret IDs (or names if useSecretNames is true) and their values from Secrets Manager
func (r *BitwardenSecretReconciler) PullSecretManagerSecretDeltas(logger logr.Logger, orgId string, authToken string, lastSync time.Time, useSecretNames bool, projectId string) (bool, map[string][]byte, error) {
	bitwardenClient, err := r.BitwardenClientFactory.GetBitwardenClient()
	if err != nil {
		logger.Error(err, "Failed to create client")
		return false, nil, err
	}

	err = bitwardenClient.AccessTokenLogin(authToken, &r.StatePath)
	if err != nil {
		logger.Error(err, "Failed to authenticate")
		return false, nil, err
	}

	secrets := map[string][]byte{}

	smSecretResponse, err := bitwardenClient.Secrets().Sync(orgId, &lastSync)

	if err != nil {
		logger.Error(err, "Failed to get secrets since last sync.")
		return false, nil, err
	}

	if smSecretResponse == nil {
		logger.Info("No secret response from Bitwarden")
		return false, nil, nil
	}

	smSecretVals := smSecretResponse.Secrets

	// Filter by project ID if specified
	if projectId != "" {
		filtered := smSecretVals[:0]
		for _, s := range smSecretVals {
			if s.ProjectID != nil && *s.ProjectID == projectId {
				filtered = append(filtered, s)
			}
		}
		smSecretVals = filtered
	}

	// Use UUIDs as keys
	if !useSecretNames {
		for _, smSecretVal := range smSecretVals {
			secrets[smSecretVal.ID] = []byte(smSecretVal.Value)
		}
		defer bitwardenClient.Close()
		return smSecretResponse.HasChanges, secrets, nil
	}

	// Use secret names with validation and duplicate detection
	seenKeys := make(map[string][]string) // Track duplicates: key -> []secretIDs
	var k8sInvalidKeys []string

	// First pass: validate K8s compliance (error), POSIX compliance (warn), and detect duplicates (error)
	for _, smSecretVal := range smSecretVals {
		secretKey := smSecretVal.Key

		// Validate Kubernetes compliance
		if err := ValidateK8sSecretKeyName(secretKey); err != nil {
			k8sInvalidKeys = append(k8sInvalidKeys,
				fmt.Sprintf("'%s' (ID: %s): %s", secretKey, smSecretVal.ID, err.Error()))
		} else {
			// Only check POSIX compliance if K8s validation passed
			// Validate POSIX compliance - this is a soft warning for env var compatibility
			if err := ValidateSecretKeyName(secretKey); err != nil {
				logger.Info("Secret name is not POSIX-compliant and may not work as an environment variable",
					"secretId", smSecretVal.ID,
					"secretKey", secretKey,
					"warning", err.Error())
			}
		}

		// Track for duplicate detection
		seenKeys[secretKey] = append(seenKeys[secretKey], smSecretVal.ID)
	}

	// Fail if any keys are invalid for Kubernetes
	if len(k8sInvalidKeys) > 0 {
		errMsg := "Secret key names invalid for Kubernetes:\n"
		for _, key := range k8sInvalidKeys {
			errMsg += fmt.Sprintf("  - %s\n", key)
		}
		errMsg += "\nKubernetes secret data keys must consist of alphanumeric characters, '-', '_', or '.'"

		defer bitwardenClient.Close()
		return false, nil, errors.New(errMsg)
	}

	// Check for duplicates
	var duplicates []string
	for key, ids := range seenKeys {
		if len(ids) > 1 {
			duplicates = append(duplicates,
				fmt.Sprintf("'%s' (IDs: %v)", key, ids))
		}
	}

	// Fail if duplicates found
	if len(duplicates) > 0 {
		errMsg := "Duplicate secret key names detected:\n"
		for _, dup := range duplicates {
			errMsg += fmt.Sprintf("  - %s\n", dup)
		}
		errMsg += "\nMultiple secrets with the same name. Use unique names for secrets or disable useSecretNames."

		defer bitwardenClient.Close()
		return false, nil, errors.New(errMsg)
	}

	// Second pass: build the secrets map using names
	for _, smSecretVal := range smSecretVals {
		secrets[smSecretVal.Key] = []byte(smSecretVal.Value)
	}

	defer bitwardenClient.Close()
	return smSecretResponse.HasChanges, secrets, nil
}

func CreateK8sSecret(bwSecret *operatorsv1.BitwardenSecret) *corev1.Secret {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        bwSecret.Spec.SecretName,
			Namespace:   bwSecret.Namespace,
			Labels:      map[string]string{},
			Annotations: map[string]string{},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{},
	}
	return secret
}

func ApplySecretMap(secrets map[string][]byte, bwSecret *operatorsv1.BitwardenSecret, k8sSecret *corev1.Secret) {
	k8sSecret.Data = make(map[string][]byte)

	//If we are doing a straight up synch with no map, dump them across and return
	//useSecretNames implies onlyMappedSecrets=false when no SecretMap is provided
	if (!bwSecret.Spec.OnlyMappedSecrets || bwSecret.Spec.UseSecretNames) && len(bwSecret.Spec.SecretMap) == 0 {
		k8sSecret.Data = secrets
		return
	}

	for key, secret := range secrets {
		mapping, isThere := FindSecretMapByBwSecretId(&bwSecret.Spec, key) //see if this particular secret is in the map
		if bwSecret.Spec.OnlyMappedSecrets && !bwSecret.Spec.UseSecretNames && !isThere {
			continue //Not in map and we're only synching mapped secrets (without useSecretNames), so move on.
		}

		targetKey := key //defaulting to BwSecretId
		if isThere {
			targetKey = mapping.SecretKeyName //Found in map, so set the target key to the alias
		}

		k8sSecret.Data[targetKey] = secret
	}
}

// encoding/json sorts map keys, so equal data always yields the same hash.
func hashSecretData(data map[string][]byte) [sha256.Size]byte {
	b, _ := json.Marshal(data)
	return sha256.Sum256(b)
}

func matchesAppliedData(name types.NamespacedName, data map[string][]byte) bool {
	applied, ok := appliedDataHashes.Load(name)
	return ok && applied.([sha256.Size]byte) == hashSecretData(data)
}

// FindSecretMapByBwSecretId returns the SecretMap entry with the specified BwSecretId, if found.
func FindSecretMapByBwSecretId(spec *operatorsv1.BitwardenSecretSpec, bwSecretId string) (operatorsv1.SecretMap, bool) {
	if spec.SecretMap == nil {
		return operatorsv1.SecretMap{}, false
	}

	for _, sm := range spec.SecretMap {
		if sm.BwSecretId == bwSecretId {
			return sm, true
		}
	}

	return operatorsv1.SecretMap{}, false
}

var SetK8sSecretAnnotations = func(bwSecret *operatorsv1.BitwardenSecret, secret *corev1.Secret) error {
	if secret.ObjectMeta.Annotations == nil {
		secret.ObjectMeta.Annotations = make(map[string]string)
	}

	secret.ObjectMeta.Annotations[AnnotationSyncTime] = time.Now().UTC().Format(time.RFC3339Nano)

	if bwSecret.Spec.SecretMap == nil {
		delete(secret.ObjectMeta.Annotations, AnnotationCustomMap)
	} else {
		bytes, err := json.MarshalIndent(bwSecret.Spec.SecretMap, "", "  ")
		if err != nil {
			return err
		}
		secret.ObjectMeta.Annotations[AnnotationCustomMap] = string(bytes)
	}

	return nil
}

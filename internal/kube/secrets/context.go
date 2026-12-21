package secrets

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/skupperproject/skupper/internal/qdr"
	corev1 "k8s.io/api/core/v1"
)

const (
	AnnotationKeyTlsPriorValidRevisions = "skupper.io/tls-prior-valid-revisions"
	AnnotationKeyTlsProfileRevisions    = "internal.skupper.io/tls-profile-revisions"

	annotationKeySslProfileContext = "internal.skupper.io/tls-profile-context"
)

// IsTlsCredentialSecret reports whether a secret should be treated as TLS credentials.
// Presence checks stay permissive; kube-adaptor determines usable contents per sslProfile.
func IsTlsCredentialSecret(secret *corev1.Secret) bool {
	if secret == nil || secret.Data == nil || secret.Type == corev1.SecretTypeBasicAuth {
		return false
	}
	if secret.Type == corev1.SecretTypeTLS {
		return true
	}
	if secret.Type == corev1.SecretTypeOpaque || secret.Type == "" {
		return len(secret.Data["ca.crt"]) > 0
	}
	return false
}

type profileContext struct {
	ProfileName string `json:"profileName"`
	Ordinal     uint64 `json:"ordinal"`
}

type profileContextSet []profileContext

// TLSProfileRevision stores durable per-profile revision state on router ConfigMaps.
type TLSProfileRevision struct {
	ProfileName        string `json:"profileName"`
	Ordinal            uint64 `json:"ordinal"`
	OldestValidOrdinal uint64 `json:"oldestValidOrdinal,omitempty"`
	ContentSHA256      string `json:"contentSHA256,omitempty"`
}

// ObserveTLSProfileRevisions merges revision annotations and active SslProfiles across router ConfigMaps.
func ObserveTLSProfileRevisions(configMaps []*corev1.ConfigMap, configs []*qdr.RouterConfig) map[string]TLSProfileRevision {
	entries := map[string]TLSProfileRevision{}
	for _, cm := range configMaps {
		if cm == nil || cm.Annotations == nil {
			continue
		}
		var parsed []TLSProfileRevision
		if err := json.Unmarshal([]byte(cm.Annotations[AnnotationKeyTlsProfileRevisions]), &parsed); err != nil {
			continue
		}
		for _, entry := range parsed {
			if entry.ProfileName != "" {
				mergeTLSRevision(entries, entry)
			}
		}
	}
	for _, config := range configs {
		if config == nil {
			continue
		}
		for name, profile := range config.SslProfiles {
			if profile.Ordinal == 0 && profile.OldestValidOrdinal == 0 {
				continue
			}
			mergeTLSRevision(entries, TLSProfileRevision{
				ProfileName:        name,
				Ordinal:            profile.Ordinal,
				OldestValidOrdinal: profile.OldestValidOrdinal,
			})
		}
	}
	return entries
}

func mergeTLSRevision(entries map[string]TLSProfileRevision, entry TLSProfileRevision) {
	cur, ok := entries[entry.ProfileName]
	if !ok {
		entries[entry.ProfileName] = entry
		return
	}
	cur.OldestValidOrdinal = max(cur.OldestValidOrdinal, entry.OldestValidOrdinal)
	if entry.Ordinal > cur.Ordinal {
		cur.Ordinal = entry.Ordinal
		cur.ContentSHA256 = entry.ContentSHA256
	} else if entry.Ordinal == cur.Ordinal {
		if cur.ContentSHA256 == "" {
			cur.ContentSHA256 = entry.ContentSHA256
		} else if entry.ContentSHA256 != "" && entry.ContentSHA256 != cur.ContentSHA256 {
			cur.ContentSHA256 = ""
		}
	}
	entries[entry.ProfileName] = cur
}

// WriteTLSProfileRevisions stores sorted revisions on a router ConfigMap annotation.
func WriteTLSProfileRevisions(cm *corev1.ConfigMap, revisions map[string]TLSProfileRevision) error {
	if len(revisions) == 0 {
		if cm.Annotations != nil {
			delete(cm.Annotations, AnnotationKeyTlsProfileRevisions)
		}
		return nil
	}
	ordered := make([]TLSProfileRevision, 0, len(revisions))
	for _, name := range slices.Sorted(maps.Keys(revisions)) {
		ordered = append(ordered, revisions[name])
	}
	raw, err := json.Marshal(ordered)
	if err != nil {
		return err
	}
	if cm.Annotations == nil {
		cm.Annotations = map[string]string{}
	}
	cm.Annotations[AnnotationKeyTlsProfileRevisions] = string(raw)
	return nil
}

// resolveProfileRevision computes the next monotonic revision for Secret content.
func resolveProfileRevision(secret *corev1.Secret, previous profileContextSet, profileName string, configOrdinal, configOldest uint64, stored TLSProfileRevision, prior uint64) (TLSProfileRevision, error) {
	var secretOrdinal uint64
	for _, entry := range previous {
		if entry.ProfileName == profileName {
			secretOrdinal = max(secretOrdinal, entry.Ordinal)
		}
	}
	var sum [32]byte
	updateSecretChecksum(secret, &sum)
	contentSum := fmt.Sprintf("%x", sum)

	cfgOrdinal := max(configOrdinal, configOldest, stored.Ordinal, stored.OldestValidOrdinal)
	oldest := max(configOldest, stored.OldestValidOrdinal)
	floor := max(cfgOrdinal, secretOrdinal, oldest)

	var next uint64
	switch {
	case floor == 0:
		next = 1
	case stored.ContentSHA256 == contentSum && floor == stored.Ordinal:
		next = floor
	case secretOrdinal > cfgOrdinal:
		next = floor
	default:
		if floor == ^uint64(0) {
			return TLSProfileRevision{}, fmt.Errorf("TLS revision exhausted for profile %s", profileName)
		}
		next = floor + 1
	}
	if prior <= next {
		oldest = max(oldest, next-prior)
	}
	return TLSProfileRevision{
		ProfileName:        profileName,
		Ordinal:            next,
		OldestValidOrdinal: oldest,
		ContentSHA256:      contentSum,
	}, nil
}

// PlanTLSProfiles resolves revisions using the Secret, observed ConfigMap history, and config profiles.
// Persist the returned Secret before publishing the profiles and revisions in router ConfigMaps.
func PlanTLSProfiles(secret *corev1.Secret, profiles map[string]qdr.SslProfile, history map[string]TLSProfileRevision, prior uint64) (*corev1.Secret, map[string]qdr.SslProfile, map[string]TLSProfileRevision, error) {
	previous, _, err := fromSecret(secret)
	if err != nil {
		previous = nil
	}
	if override, ok := secret.Annotations[AnnotationKeyTlsPriorValidRevisions]; ok {
		if parsed, err := strconv.ParseUint(override, 10, 64); err == nil {
			prior = parsed
		}
	}
	contexts := slices.Clone(previous)
	resolved := make(map[string]qdr.SslProfile, len(profiles))
	revisions := make(map[string]TLSProfileRevision, len(profiles))
	for _, name := range slices.Sorted(maps.Keys(profiles)) {
		profile := profiles[name]
		rev, err := resolveProfileRevision(secret, previous, name, profile.Ordinal, profile.OldestValidOrdinal, history[name], prior)
		if err != nil {
			return nil, nil, nil, err
		}
		contexts = slices.DeleteFunc(contexts, func(c profileContext) bool { return c.ProfileName == name })
		contexts = append(contexts, profileContext{ProfileName: name, Ordinal: rev.Ordinal})
		profile.Ordinal = rev.Ordinal
		profile.OldestValidOrdinal = rev.OldestValidOrdinal
		resolved[name] = profile
		revisions[name] = rev
	}
	copy := secret.DeepCopy()
	if _, err := updateSecret(copy, contexts); err != nil {
		return nil, nil, nil, err
	}
	return copy, resolved, revisions, nil
}

func orderByProfileName(p1, p2 profileContext) int {
	return strings.Compare(p1.ProfileName, p2.ProfileName)
}

func equivalent(this, that profileContextSet) bool {
	if len(this) != len(that) {
		return false
	}
	if len(this) == 0 {
		return true
	}
	pThis := this
	pThat := that
	if !slices.IsSortedFunc(pThis, orderByProfileName) {
		pThis = slices.Clone(pThis)
		slices.SortFunc(pThis, orderByProfileName)
	}
	if !slices.IsSortedFunc(pThat, orderByProfileName) {
		pThat = slices.Clone(pThat)
		slices.SortFunc(pThat, orderByProfileName)
	}
	for i := range pThis {
		if pThis[i] != pThat[i] {
			return false
		}
	}
	return true
}

func fromSecret(secret *corev1.Secret) (profileContextSet, bool, error) {
	var context profileContextSet
	if secret == nil || secret.Annotations == nil {
		return context, false, nil
	}
	val, ok := secret.Annotations[annotationKeySslProfileContext]
	if !ok {
		return context, false, nil
	}
	return context, true, json.Unmarshal([]byte(val), &context)
}

func updateSecret(secret *corev1.Secret, context profileContextSet) (bool, error) {
	if len(context) == 0 {
		if secret.Annotations != nil {
			_, ok := secret.Annotations[annotationKeySslProfileContext]
			if ok {
				delete(secret.Annotations, annotationKeySslProfileContext)
				return true, nil
			}
		}
		return false, nil
	}
	slices.SortFunc(context, orderByProfileName)
	prev, _, err := fromSecret(secret)
	if err == nil && equivalent(prev, context) {
		return false, nil
	}
	raw, err := json.Marshal(context)
	if err != nil {
		return true, err
	}
	if secret.Annotations == nil {
		secret.Annotations = make(map[string]string)
	}
	secret.Annotations[annotationKeySslProfileContext] = string(raw)
	return true, nil
}

// updateSecretChecksum updates a sha256 checksum with a Secret's Data fields.
// Returns true when updated.
func updateSecretChecksum(secret *corev1.Secret, checksum *[32]byte) bool {
	var tmp [32]byte
	hash := sha256.New()
	keys := make([]string, 0, len(secret.Data))
	for key := range secret.Data {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		fmt.Fprintf(hash, ":%s:%d:", key, len(secret.Data[key]))
		hash.Write(secret.Data[key])
	}
	hash.Sum(tmp[:0])
	if bytes.Equal(checksum[:], tmp[:]) {
		return false
	}
	copy(checksum[:], tmp[:])
	return true
}

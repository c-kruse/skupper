package resources

import (
	"crypto/sha256"
	_ "embed"
	"fmt"
	"maps"
	"strconv"

	k8sresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	skuppertypes "github.com/skupperproject/skupper/api/types"
	"github.com/skupperproject/skupper/internal/kube/resource"
	"github.com/skupperproject/skupper/internal/kube/site/sizing"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
)

//go:embed skupper-router-deployment.yaml
var routerDeploymentTemplate string

//go:embed skupper-router-local-service.yaml
var routerLocalServiceTemplate string

type Labelling interface {
	SetLabels(namespace string, name string, kind string, labels map[string]string) bool
	SetAnnotations(namespace string, name string, kind string, annotations map[string]string) bool
	SetObjectMetadata(namespace string, name string, kind string, meta *metav1.ObjectMeta) bool
	SetPodObjectMetadata(namespace string, name string, kind string, meta *metav1.ObjectMeta) bool
}

func resourceTemplates(site *skupperv2alpha1.Site, group string, size sizing.Sizing, labelling Labelling, disableSecCtx bool, routerImage, adaptorImage skuppertypes.ImageDetails) []resource.Template {
	templates := []resource.Template{
		{
			Name:       "deployment",
			Template:   routerDeploymentTemplate,
			Parameters: getCoreParams(site, group, size, disableSecCtx, routerImage, adaptorImage).setLabelsAndAnnotations(labelling, site.Namespace, "skupper-router", "Deployment"),
		},
		{
			Name:       "localService",
			Template:   routerLocalServiceTemplate,
			Parameters: getCoreParams(site, group, size, disableSecCtx, routerImage, adaptorImage).setLabelsAndAnnotations(labelling, site.Namespace, "skupper-router-local", "Service"),
		},
	}
	return templates
}

type CoreParams struct {
	SiteId             string
	SiteName           string
	Group              string
	Replicas           int
	ServiceAccount     string
	ConfigDigest       string
	RouterImage        skuppertypes.ImageDetails
	AdaptorImage       skuppertypes.ImageDetails
	Sizing             sizing.Sizing
	Labels             map[string]string
	Annotations        map[string]string
	PodLabels          map[string]string
	PodAnnotations     map[string]string
	EnableAntiAffinity bool
	DisableSecCtx      bool
}

func (p *CoreParams) setLabelsAndAnnotations(labelling Labelling, namespace string, name string, kind string) *CoreParams {
	if labelling == nil {
		return p
	}
	p.Labels = map[string]string{}
	p.Annotations = map[string]string{}
	meta := &metav1.ObjectMeta{
		Labels:      p.Labels,
		Annotations: p.Annotations,
	}
	labelling.SetObjectMetadata(namespace, name, kind, meta)
	quoteValues(p.Labels)
	quoteValues(p.Annotations)
	if kind == "Deployment" {
		p.PodLabels = map[string]string{}
		p.PodAnnotations = map[string]string{}
		podMeta := &metav1.ObjectMeta{
			Labels:      p.PodLabels,
			Annotations: p.PodAnnotations,
		}
		labelling.SetPodObjectMetadata(namespace, name, kind, podMeta)
		quoteValues(p.PodLabels)
		quoteValues(p.PodAnnotations)
	}
	return p
}

func quoteValues(items map[string]string) {
	for key, value := range items {
		items[key] = quoted(value)
	}
}

func quoted(in string) string {
	if numeric(in) || boolean(in) {
		return "\"" + in + "\""
	}
	if needsBlockQuote(in) {
		return "|\n      " + in
	}
	return in
}

func numeric(s string) bool {
	_, err := strconv.ParseFloat(s, 64)
	return err == nil
}

func boolean(s string) bool {
	_, err := strconv.ParseBool(s)
	return err == nil
}

func needsBlockQuote(s string) bool {
	// is there a better way to test if block quoting is required?
	test := "x: " + s
	o := map[string]string{}
	err := yaml.Unmarshal([]byte(test), &o)
	if err != nil {
		return true
	}
	return false
}

type Resources struct {
	Requests map[string]string
	Limits   map[string]string
}

func (r Resources) NotEmpty() bool {
	return len(r.Requests) > 0 || len(r.Limits) > 0
}

func configDigest(config *skupperv2alpha1.SiteSpec) string {
	if config != nil {
		// add any values from spec which require a router restart if changed:
		h := sha256.New()
		if config.Edge {
			h.Write([]byte("edge"))
		} else {
			h.Write([]byte("interior"))
		}
		if dcc := config.GetRouterDataConnectionCount(); dcc != "" {
			h.Write([]byte(dcc))
		}
		if logging := config.GetRouterLogging(); logging != "" {
			h.Write([]byte(logging))
		}
		return fmt.Sprintf("%x", h.Sum(nil))
	}
	return ""
}

func getCoreParams(site *skupperv2alpha1.Site, group string, size sizing.Sizing, disableSecCtx bool, routerImage, adaptorImage skuppertypes.ImageDetails) *CoreParams {
	return &CoreParams{
		SiteId:             site.GetSiteId(),
		SiteName:           site.Name,
		Group:              group,
		Replicas:           1,
		ServiceAccount:     site.Spec.GetServiceAccount(),
		ConfigDigest:       configDigest(&site.Spec),
		RouterImage:        routerImage,
		AdaptorImage:       adaptorImage,
		Sizing:             size,
		Labels:             map[string]string{},
		EnableAntiAffinity: enableAntiAffinity(site),
		DisableSecCtx:      disableSecCtx,
	}
}

// Derive renders native infrastructure from explicit inputs. In particular,
// image selection belongs to the snapshot, not environment reads in derivation.
func Derive(site *skupperv2alpha1.Site, group string, size sizing.Sizing, labelling Labelling, disableSecCtx bool, routerImage, adaptorImage skuppertypes.ImageDetails) ([]*unstructured.Unstructured, error) {
	// Quantity text is canonicalized by the API server. Author the same native
	// representation without changing the caller's policy snapshot, otherwise
	// equivalent values such as 0.6 and 600m would cause perpetual SSA attempts.
	for _, resources := range []*sizing.ContainerResources{&size.Router, &size.Adaptor} {
		resources.Requests, resources.Limits = maps.Clone(resources.Requests), maps.Clone(resources.Limits)
		for _, values := range []map[string]string{resources.Requests, resources.Limits} {
			for key, value := range values {
				quantity, err := k8sresource.ParseQuantity(value)
				if err != nil {
					return nil, fmt.Errorf("invalid Site sizing %s: %w", key, err)
				}
				values[key] = quantity.String()
			}
		}
	}
	var result []*unstructured.Unstructured
	for _, template := range resourceTemplates(site, group, size, labelling, disableSecCtx, routerImage, adaptorImage) {
		object, err := template.Render()
		if err != nil {
			return nil, err
		}
		object.SetNamespace(site.Namespace)
		result = append(result, object)
	}
	return result, nil
}

func enableAntiAffinity(site *skupperv2alpha1.Site) bool {
	return site.Spec.HA && !getValueAsBool(site.Spec.Settings, "disable-anti-affinity")
}

func getValueAsBool(settings map[string]string, key string) bool {
	if settings == nil {
		return false
	}
	if sval, ok := settings[key]; ok {
		bval, _ := strconv.ParseBool(sval)
		return bval
	}
	return false
}

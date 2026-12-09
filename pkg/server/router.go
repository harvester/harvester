package server

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"

	"github.com/gorilla/mux"
	"github.com/rancher/apiserver/pkg/urlbuilder"
	"github.com/rancher/steve/pkg/server/router"
	"github.com/sirupsen/logrus"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/harvester/harvester/pkg/api/backuptarget"
	"github.com/harvester/harvester/pkg/api/forkliftproxy"
	"github.com/harvester/harvester/pkg/api/kubeconfig"
	"github.com/harvester/harvester/pkg/api/readyz"
	"github.com/harvester/harvester/pkg/api/supportbundle"
	"github.com/harvester/harvester/pkg/api/uiinfo"
	"github.com/harvester/harvester/pkg/auth"
	"github.com/harvester/harvester/pkg/config"
	harvesterServer "github.com/harvester/harvester/pkg/server/http"
	"github.com/harvester/harvester/pkg/server/ui"
	"github.com/harvester/harvester/pkg/util"
	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
)

const (
	localRKEStateSecretName = "local-rke-state"
	serverTokenKey          = "serverToken"
	defaultAdminUsername    = "admin"
)

type Router struct {
	ctx        context.Context
	scaled     *config.Scaled
	restConfig *rest.Config
	options    config.Options
	k8sClient  kubernetes.Interface
}

func NewRouter(ctx context.Context, scaled *config.Scaled, restConfig *rest.Config, options config.Options) (*Router, error) {
	k8sClient, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, err
	}
	return &Router{
		ctx:        ctx,
		scaled:     scaled,
		restConfig: restConfig,
		options:    options,
		k8sClient:  k8sClient,
	}, nil
}

// Routes adds some customize routes to the default router
func (r *Router) Routes(h router.Handlers) http.Handler {
	m := mux.NewRouter()
	m.UseEncodedPath()
	m.StrictSlash(true)
	authHandler := auth.LoginHandler(r.ctx, r.scaled.Management)
	// route v1-public calls to the authHandler which serves the login and logout pages
	m.PathPrefix("/v1-public").Handler(authHandler.Routes())
	m.Path("/v1/harvester/cluster/ready").HandlerFunc(clusterReadyHandler)
	m.Use(urlbuilder.RedirectRewrite)
	m.Use(recoveryMiddleware)
	// authHandler Middleware will ensure auth is needed for all endpoints
	protected := m.PathPrefix("/").Subrouter()
	protected.Use(authHandler.Middleware)
	m.Path("/").HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		http.Redirect(rw, req, "/dashboard/", http.StatusFound)
	})

	// add a prefix based handler for forklift
	forkliftProxyHandler := forkliftproxy.NewForkliftProxyHandler(r.scaled)

	protected.Path("/v1/harvester/providers/vsphere/{providerId}/{object}").Methods("GET").Handler(forkliftProxyHandler)

	// Those routes should be above /v1/harvester/{type}, otherwise, the response status code would be 404
	kcGenerateHandler := harvesterServer.NewHandler(kubeconfig.NewGenerateHandler(r.scaled, r.options))
	protected.Path("/v1/harvester/kubeconfig").Methods("POST").Handler(verifyAuthMiddleware(kcGenerateHandler))
	protected.Path("/v1/harvester/kubeconfig").Methods("GET").Handler(verifyAuthMiddleware(kcGenerateHandler))

	uiInfoHandler := harvesterServer.NewHandler(uiinfo.NewUIInfoHandler(r.scaled, r.options))
	m.Path("/v1/harvester/ui-info").Methods("GET").Handler(uiInfoHandler)
	m.PathPrefix("/v1/harvester/plugin-assets").Handler(ui.Vue.PluginServeAsset())

	sbDownloadHandler := harvesterServer.NewHandler(supportbundle.NewDownloadHandler(r.scaled, r.options.Namespace))
	protected.Path("/v1/harvester/supportbundles/{bundleName}/download").Methods("GET").Handler(sbDownloadHandler)

	btHealthyHandler := harvesterServer.NewHandler(backuptarget.NewHealthyHandler(r.scaled))
	protected.Path("/v1/harvester/backuptarget/healthz").Methods("GET").Handler(btHealthyHandler)

	readyzHandlerv1 := harvesterServer.NewHandler(readyz.NewReadyzHandler(
		r.scaled.CoreFactory.Core().V1().Pod().Cache(),
		r.scaled.Management.RKEFactory.Rke().V1().RKEControlPlane().Cache()))
	m.Path("/v1/harvester/readyz").Methods("GET").Handler(authMiddleware(r.scaled.CoreFactory.Core().V1().Secret().Cache(), readyzHandlerv1))

	// --- END of preposition routes ---

	// adds collection action support
	protected.Path("/v1/{type}").Queries("action", "{action}").Handler(h.K8sResource)

	// aggregation at /v1/harvester/
	// By default vars are split by slashes. Use a custom matcher to generate the name var.
	matchV1Harvester := func(r *http.Request, match *mux.RouteMatch) bool {
		if r.URL.Path == "/v1/harvester" {
			match.Vars = map[string]string{"name": "v1/harvester"}
			return true
		}
		return false
	}
	protected.Path("/v1/harvester").MatcherFunc(matchV1Harvester).Handler(h.APIRoot)
	protected.Path("/v1/harvester/{type}").Handler(h.K8sResource)
	protected.Path("/v1/harvester/{type}").Queries("action", "{action}").Handler(h.K8sResource)
	protected.Path("/v1/harvester/{type}/{nameorns}").Queries("link", "{link}").Handler(h.K8sResource)
	protected.Path("/v1/harvester/{type}/{nameorns}").Queries("action", "{action}").Handler(h.K8sResource)
	protected.Path("/v1/harvester/{type}/{nameorns}").Handler(h.K8sResource)
	protected.Path("/v1/harvester/{type}/{namespace}/{name}").Queries("action", "{action}").Handler(h.K8sResource)
	protected.Path("/v1/harvester/{type}/{namespace}/{name}").Queries("link", "{link}").Handler(h.K8sResource)
	protected.Path("/v1/harvester/{type}/{namespace}/{name}").Handler(h.K8sResource)
	protected.Path("/v1/harvester/{type}/{namespace}/{name}/{link}").Handler(h.K8sResource)

	vueUI := ui.Vue
	m.Handle("/dashboard/", vueUI.IndexFile())
	m.PathPrefix("/dashboard/").Handler(vueUI.IndexFileOnNotFound())

	m.NotFoundHandler = authHandler.Middleware(router.Routes(h))

	return m
}

func authMiddleware(secretCache ctlcorev1.SecretCache, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		if !strings.HasPrefix(authHeader, "Bearer ") {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte("Bearer token required")) // nolint: errcheck
			return
		}

		providedToken := strings.TrimPrefix(authHeader, "Bearer ")

		actualToken, err := getTokenFromSecret(secretCache)
		if err != nil {
			logrus.WithError(err).Error("Failed to get token from secret")
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("Internal server error")) // nolint: errcheck
			return
		}

		if err := validateToken(actualToken, providedToken); err != nil {
			logrus.WithError(err).Warn("Token validation failed")
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte("Unauthorized")) // nolint: errcheck
			return
		}

		next.ServeHTTP(w, r)
	})
}

func validateToken(actualToken, providedToken string) error {
	actualBytes := []byte(actualToken)
	providedBytes := []byte(providedToken)
	if subtle.ConstantTimeCompare(actualBytes, providedBytes) != 1 {
		return fmt.Errorf("tokens do not match")
	}
	return nil
}

func getTokenFromSecret(secretCache ctlcorev1.SecretCache) (string, error) {
	secret, err := secretCache.Get(util.FleetLocalNamespaceName, localRKEStateSecretName)
	if err != nil {
		return "", fmt.Errorf("failed to get secret %s/%s: %s", util.FleetLocalNamespaceName, localRKEStateSecretName, err.Error())
	}

	tokenBytes, ok := secret.Data[serverTokenKey]
	if !ok {
		return "", fmt.Errorf("token key %s not found in secret", serverTokenKey)
	}

	if len(tokenBytes) == 0 {
		return "", fmt.Errorf("token is empty in secret")
	}

	return string(tokenBytes), nil
}

func recoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if err := recover(); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				w.Write([]byte(fmt.Sprint(err))) // nolint: errcheck
				logrus.WithFields(logrus.Fields{
					"err":   err,
					"stack": string(debug.Stack()),
				}).Error("Recovered panic in Routes")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func parseRancherServerURL(endpoint string) (string, string, error) {
	if endpoint == "" {
		return "", "", nil
	}

	u, err := url.Parse(endpoint)
	if err != nil {
		return "", "", err
	}

	return u.Host, u.Scheme, nil
}

func verifyAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// limit access to admin user
		extraUsername := r.Header.Get("Impersonate-Extra-Username")
		logrus.Infof("Impersonate-Extra-Username: %s", extraUsername)
		if extraUsername == "" {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte("Unauthorized")) // nolint: errcheck
			return
		}

		next.ServeHTTP(w, r)
	})
}

// clusterReadyHandler is unauthenticated check for readiness
// this is used by the installer to mark the cluster as ready
// and replaces the call to /v1/harvester/cluster/local
func clusterReadyHandler(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("ready")) // nolint: errcheck
}

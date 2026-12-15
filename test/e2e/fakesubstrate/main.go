// Command fakesubstrate is a fake Agent Substrate for the actor e2e tests
// (the actors profile, test/e2e/manifests/actors). It serves, in one pod:
//
//   - the control API, on :443 over TLS: the in-memory fake of
//     workflow/actors/substrate/fakesubstrate, which runs each resumed actor
//     as a pod;
//   - the actor token issuer, on :8443 over TLS: OpenID discovery and the
//     keys of the actor JWTs;
//   - the egress gateway, on :3128: a forward proxy that actor pods send
//     their HTTP through, which applies the actor's egress policy and puts
//     an actor JWT in the requests its rules ask for;
//   - test controls, on :8081, which the tests reach through the API
//     server's service proxy.
//
// Its TLS certificate, and the CA that signed it, are generated at start-up
// and kept in a Secret, whose CA the workflow controller trusts; the CA is
// also put in a ClusterTrustBundle, which argo-agent trusts (tls.go).
//
// It is a test double, not Agent Substrate: an actor's pod keeps running
// while the actor is suspended, and a pod's death is reported as a crash.
// Of an actor's state, only /work is kept across a revert or a fork: it is
// tarred at every suspend and tag, and a reverted or forked actor gets a new
// pod with it restored (snapshots.go).
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/ateapi"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/fakesubstrate"
)

const (
	// labelActor and labelAtespace name the actor an actor pod runs.
	labelActor    = "fake.ate.dev/actor"
	labelAtespace = "fake.ate.dev/atespace"
	// annotationActor holds the actor's name, which the pod's info volume
	// projects as the name file.
	annotationActor = "fake.ate.dev/actor-name"
	// annotationWorkerSelector holds the actor template's worker selector,
	// as sorted key=value pairs joined by commas, which the pod's info
	// volume projects as the worker-selector file, for the tests: the fake
	// has no worker pools and runs every actor in its own namespace.
	annotationWorkerSelector = "fake.ate.dev/worker-selector"
)

func main() {
	var o options
	flag.StringVar(&o.namespace, "namespace", os.Getenv("POD_NAMESPACE"), "the namespace actor pods run in")
	flag.StringVar(&o.atespaces, "atespaces", "argo-e2e", "comma-separated atespaces to create")
	flag.StringVar(&o.issuer, "issuer", "https://fake-substrate.argo.svc:8443", "the actor token issuer's URL")
	flag.StringVar(&o.gatewayURL, "gateway-url", "http://fake-substrate.argo.svc:3128", "the egress gateway URL actor pods use as their HTTP proxy")
	flag.StringVar(&o.executorImage, "executor-image", "", "the image actor pods mount argoexec from, in place of the actor template's (empty keeps it)")
	flag.StringVar(&o.service, "service", "fake-substrate", "the Service whose DNS names the TLS certificate of the control API and the issuer is for")
	flag.StringVar(&o.tlsSecret, "tls-secret", "fake-substrate-tls", "the Secret the TLS certificate and its CA are kept in, whose ca.crt the workflow controller trusts")
	flag.StringVar(&o.trustBundle, "trust-bundle", "fake.ate.dev:issuer:e2e", "the ClusterTrustBundle of the CA, which argo-agent trusts the issuer with")
	flag.StringVar(&o.trustBundleSigner, "trust-bundle-signer", "fake.ate.dev/issuer", "the ClusterTrustBundle's signer name")
	flag.Parse()
	if err := run(o); err != nil {
		log.Fatal(err)
	}
}

type options struct {
	namespace, atespaces, issuer, gatewayURL, executorImage string
	service, tlsSecret, trustBundle, trustBundleSigner      string
}

func run(o options) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if o.namespace == "" {
		return errors.New("--namespace or POD_NAMESPACE is required")
	}
	restConfig, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	kube, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return err
	}
	cert, err := serverCertificate(ctx, kube, o, time.Now())
	if err != nil {
		return err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	f := &fake{
		Server:     fakesubstrate.New(),
		kube:       kube,
		restConfig: restConfig,
		snaps:      newSnapshots(),
		opts:       o,
		key:        key,
		kid:        strconv.FormatInt(time.Now().UnixNano(), 36),
		ips:        map[string]actorRef{},
	}
	// An asynchronous suspend's snapshot is never stored, as on Substrate,
	// where atelet uploads it only after its upload delay (5 minutes by
	// default): a step that waits for one times out.
	f.SetAsyncUploads(true)
	for a := range strings.SplitSeq(o.atespaces, ",") {
		if a = strings.TrimSpace(a); a != "" {
			f.AddAtespace(a)
		}
	}

	tlsConfig := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	grpcServer := grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsConfig)), grpc.UnaryInterceptor(f.intercept))
	ateapi.RegisterControlServer(grpcServer, f)
	grpcLis, err := (&net.ListenConfig{}).Listen(ctx, "tcp", ":443")
	if err != nil {
		return err
	}
	issuer := &http.Server{Addr: ":8443", Handler: f.issuerHandler(), TLSConfig: tlsConfig, ReadHeaderTimeout: 10 * time.Second}
	gateway := &http.Server{Addr: ":3128", Handler: http.HandlerFunc(f.gateway), ReadHeaderTimeout: 10 * time.Second}
	controls := &http.Server{Addr: ":8081", Handler: f.controlHandler(), ReadHeaderTimeout: 10 * time.Second}

	errs := make(chan error, 4)
	go func() { errs <- grpcServer.Serve(grpcLis) }()
	go func() { errs <- issuer.ListenAndServeTLS("", "") }()
	go func() { errs <- gateway.ListenAndServe() }()
	go func() { errs <- controls.ListenAndServe() }()
	go f.watchPods(ctx)
	log.Printf("fake Agent Substrate serving: control API :443, issuer %s, gateway :3128, controls :8081", o.issuer)
	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	grpcServer.Stop()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, s := range []*http.Server{issuer, gateway, controls} {
		_ = s.Shutdown(shutdown)
	}
	return err
}

type actorRef struct{ atespace, name string }

// fake is the in-memory control API, which runs actors as pods.
type fake struct {
	*fakesubstrate.Server
	kube       kubernetes.Interface
	restConfig *rest.Config
	snaps      *snapshots
	opts       options

	key *ecdsa.PrivateKey
	kid string

	// unavailable makes every control API call fail Unavailable.
	unavailable atomic.Bool

	mu sync.Mutex
	// ips maps an actor pod's IP to its actor.
	ips map[string]actorRef
}

// intercept refuses calls without a bearer token, as Agent Substrate
// refuses them, and every call while the fake is unavailable. It does not
// verify the token: the controller's is a projected ServiceAccount token.
func (f *fake) intercept(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if f.unavailable.Load() {
		return nil, status.Error(codes.Unavailable, "the fake Agent Substrate is unavailable")
	}
	md, _ := metadata.FromIncomingContext(ctx)
	if got := md.Get("authorization"); len(got) != 1 || !strings.HasPrefix(got[0], "Bearer ") || len(got[0]) == len("Bearer ") {
		return nil, status.Error(codes.Unauthenticated, "missing bearer token")
	}
	return f.Interceptor(ctx, req, info, handler)
}

// ResumeActor resumes the actor and starts its pod if it has none.
func (f *fake) ResumeActor(ctx context.Context, req *ateapi.ResumeActorRequest) (*ateapi.ResumeActorResponse, error) {
	resp, err := f.Server.ResumeActor(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := f.ensurePod(ctx, resp.GetActor()); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to start the actor's pod: %v", err)
	}
	return resp, nil
}

// DeleteActor deletes the actor and its pod.
func (f *fake) DeleteActor(ctx context.Context, req *ateapi.DeleteActorRequest) (*ateapi.Actor, error) {
	a, err := f.Server.DeleteActor(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := f.deletePods(ctx, req.GetActor().GetAtespace(), req.GetActor().GetName()); err != nil {
		log.Printf("failed to delete the pod of actor %s/%s: %v", req.GetActor().GetAtespace(), req.GetActor().GetName(), err)
	}
	f.snaps.forget(actorRef{req.GetActor().GetAtespace(), req.GetActor().GetName()})
	return a, nil
}

func actorSelector(atespace, name string) string {
	return labelAtespace + "=" + atespace + "," + labelActor + "=" + name
}

// deletePods deletes the actor's pods, and the ConfigMaps of /work they
// restored.
func (f *fake) deletePods(ctx context.Context, atespace, name string) error {
	selector := metav1.ListOptions{LabelSelector: actorSelector(atespace, name)}
	if err := f.kube.CoreV1().ConfigMaps(f.opts.namespace).DeleteCollection(ctx, metav1.DeleteOptions{}, selector); err != nil {
		return err
	}
	return f.kube.CoreV1().Pods(f.opts.namespace).DeleteCollection(ctx, metav1.DeleteOptions{GracePeriodSeconds: new(int64(1))}, selector)
}

// ensurePod creates the pod that runs actor a, unless it has one.
func (f *fake) ensurePod(ctx context.Context, a *ateapi.Actor) error {
	atespace, name := a.GetMetadata().GetAtespace(), a.GetMetadata().GetName()
	pods, err := f.kube.CoreV1().Pods(f.opts.namespace).List(ctx, metav1.ListOptions{LabelSelector: actorSelector(atespace, name)})
	if err != nil {
		return err
	}
	if slices.ContainsFunc(pods.Items, func(p apiv1.Pod) bool { return p.DeletionTimestamp == nil }) {
		return nil
	}
	var tmpl *ateapi.ActorTemplate
	for _, t := range f.Templates(atespace) {
		if t.GetMetadata().GetName() == a.GetActorTemplate().GetName() {
			tmpl = t
		}
	}
	if tmpl == nil || len(tmpl.GetContainers()) != 1 {
		return fmt.Errorf("actor %s/%s has no actor template with one container", atespace, name)
	}
	pod, err := f.actorPod(atespace, name, tmpl)
	if err != nil {
		return err
	}
	if err = f.restoreWork(ctx, actorRef{atespace, name}, pod); err != nil {
		return err
	}
	_, err = f.kube.CoreV1().Pods(f.opts.namespace).Create(ctx, pod, metav1.CreateOptions{})
	return err
}

// actorPod is the pod that runs an actor of tmpl: its container, with the
// template's executor image volume, its name in the info volume, an
// emptyDir for each durable directory, and the gateway as its HTTP proxy.
func (f *fake) actorPod(atespace, name string, tmpl *ateapi.ActorTemplate) (*apiv1.Pod, error) {
	c := tmpl.GetContainers()[0]
	env := []apiv1.EnvVar{{Name: "HTTP_PROXY", Value: f.opts.gatewayURL}, {Name: "http_proxy", Value: f.opts.gatewayURL}}
	for _, e := range c.GetEnv() {
		env = append(env, apiv1.EnvVar{Name: e.GetName(), Value: e.GetValue()})
	}
	var mounts []apiv1.VolumeMount
	for _, m := range c.GetVolumeMounts() {
		mounts = append(mounts, apiv1.VolumeMount{Name: m.GetName(), MountPath: m.GetMountPath()})
	}
	var volumes []apiv1.Volume
	for _, v := range tmpl.GetVolumes() {
		vol := apiv1.Volume{Name: v.GetName()}
		switch {
		case v.GetImage() != nil:
			ref := v.GetImage().GetReference()
			if f.opts.executorImage != "" {
				ref = f.opts.executorImage
			}
			vol.Image = &apiv1.ImageVolumeSource{Reference: ref, PullPolicy: apiv1.PullIfNotPresent}
		case v.GetSystemInfo() != nil:
			vol.DownwardAPI = &apiv1.DownwardAPIVolumeSource{Items: []apiv1.DownwardAPIVolumeFile{{
				Path:     "name",
				FieldRef: &apiv1.ObjectFieldSelector{FieldPath: "metadata.annotations['" + annotationActor + "']"},
			}, {
				Path:     "worker-selector",
				FieldRef: &apiv1.ObjectFieldSelector{FieldPath: "metadata.annotations['" + annotationWorkerSelector + "']"},
			}}}
		case v.GetDurableDir() != nil:
			vol.EmptyDir = &apiv1.EmptyDirVolumeSource{}
		default:
			return nil, fmt.Errorf("volume %s: the fake supports image, system info and durable directory volumes only", v.GetName())
		}
		volumes = append(volumes, vol)
	}
	return &apiv1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "actor-",
			Labels:       map[string]string{labelAtespace: atespace, labelActor: name},
			Annotations:  map[string]string{annotationActor: name, annotationWorkerSelector: workerSelector(tmpl)},
		},
		Spec: apiv1.PodSpec{
			RestartPolicy:                 apiv1.RestartPolicyNever,
			AutomountServiceAccountToken:  new(false),
			TerminationGracePeriodSeconds: new(int64(1)),
			Containers: []apiv1.Container{{
				Name:         c.GetName(),
				Image:        c.GetImage(),
				Command:      c.GetCommand(),
				Args:         c.GetArgs(),
				Env:          env,
				VolumeMounts: mounts,
			}},
			Volumes: volumes,
		},
	}, nil
}

// workerSelector is tmpl's worker selector as sorted key=value pairs joined
// by commas, or empty for any worker pool.
func workerSelector(tmpl *ateapi.ActorTemplate) string {
	labels := tmpl.GetWorkerSelector().GetMatchLabels()
	pairs := make([]string, 0, len(labels))
	for _, key := range slices.Sorted(maps.Keys(labels)) {
		pairs = append(pairs, key+"="+labels[key])
	}
	return strings.Join(pairs, ",")
}

// watchPods keeps the IP of each actor pod, for the gateway, and crashes
// the actor of a pod that has stopped.
func (f *fake) watchPods(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		pods, err := f.kube.CoreV1().Pods(f.opts.namespace).List(ctx, metav1.ListOptions{LabelSelector: labelActor})
		if err == nil {
			ips := map[string]actorRef{}
			for _, p := range pods.Items {
				ref := actorRef{p.Labels[labelAtespace], p.Labels[labelActor]}
				if p.Status.PodIP != "" && p.DeletionTimestamp == nil {
					ips[p.Status.PodIP] = ref
				}
				if p.DeletionTimestamp == nil && (p.Status.Phase == apiv1.PodFailed || p.Status.Phase == apiv1.PodSucceeded) {
					f.crash(ctx, ref, &p)
				}
			}
			f.mu.Lock()
			f.ips = ips
			f.mu.Unlock()
		} else if ctx.Err() == nil {
			log.Printf("failed to list actor pods: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// crash crashes the actor whose pod stopped, and deletes the pod, so the
// actor is started again if it is resumed.
func (f *fake) crash(ctx context.Context, ref actorRef, pod *apiv1.Pod) {
	reason := "the actor's pod " + pod.Name + " stopped"
	for _, s := range pod.Status.ContainerStatuses {
		if t := s.State.Terminated; t != nil {
			reason = fmt.Sprintf("the actor's process exited with code %d (%s)", t.ExitCode, t.Reason)
		}
	}
	if a := f.Actor(ref.atespace, ref.name); a != nil && a.GetStatus().GetState() == ateapi.ActorState_ACTOR_STATE_RUNNING {
		if err := f.Crash(ref.atespace, ref.name, reason); err == nil {
			log.Printf("actor %s/%s crashed: %s", ref.atespace, ref.name, reason)
		}
	}
	if err := f.kube.CoreV1().Pods(f.opts.namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil && !apierr.IsNotFound(err) {
		log.Printf("failed to delete pod %s: %v", pod.Name, err)
	}
}

// issuerHandler serves the issuer's OpenID discovery document and keys.
func (f *fake) issuerHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{
			"issuer":                                f.opts.issuer,
			"jwks_uri":                              f.opts.issuer + "/keys",
			"id_token_signing_alg_values_supported": []string{string(jose.ES256)},
			"subject_types_supported":               []string{"public"},
			"response_types_supported":              []string{"id_token"},
		})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &f.key.PublicKey, KeyID: f.kid, Algorithm: string(jose.ES256), Use: "sig"}}})
	})
	return mux
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// token is an actor JWT naming the actor, for audience.
func (f *fake) token(ref actorRef, audience string, lifetime time.Duration) (string, error) {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: f.key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", f.kid))
	if err != nil {
		return "", err
	}
	now := time.Now()
	return jwt.Signed(signer).Claims(jwt.Claims{
		Issuer:   f.opts.issuer,
		Subject:  "actor/" + ref.atespace + "/" + ref.name,
		Audience: jwt.Audience{audience},
		IssuedAt: jwt.NewNumericDate(now),
		Expiry:   jwt.NewNumericDate(now.Add(lifetime)),
	}).Serialize()
}

// gateway forwards an actor pod's request if the actor's egress policy has
// a rule for its host and port, applying the rule's actor JWT, and refuses
// it otherwise: Agent Substrate denies egress no rule allows.
func (f *fake) gateway(w http.ResponseWriter, r *http.Request) {
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	f.mu.Lock()
	ref, ok := f.ips[ip]
	f.mu.Unlock()
	if !ok {
		http.Error(w, "the fake egress gateway serves actor pods only", http.StatusForbidden)
		return
	}
	host, port := r.URL.Hostname(), r.URL.Port()
	if r.Method == http.MethodConnect {
		host, port, _ = net.SplitHostPort(r.Host)
	} else if port == "" {
		port = "80"
	}
	n, _ := strconv.Atoi(port)
	policy := f.EgressPolicy(ref.atespace, ref.name)
	if r.Method == http.MethodConnect {
		if !slices.ContainsFunc(policy.GetRules(), func(rule *ateapi.EgressRule) bool {
			t := rule.GetTlsPassthrough()
			return t != nil && matches(t.GetHostnames(), t.GetPorts(), host, n)
		}) {
			http.Error(w, "egress denied", http.StatusForbidden)
			return
		}
		tunnel(w, r)
		return
	}
	var rule *ateapi.HttpRule
	for _, e := range policy.GetRules() {
		if h := e.GetHttp(); h != nil && matches(h.GetHostnames(), h.GetPorts(), host, n) {
			rule = h
		}
	}
	if rule == nil {
		http.Error(w, "egress denied", http.StatusForbidden)
		return
	}
	header := http.Header{}
	for _, h := range rule.GetEffects().GetReplaceHeaders() {
		src := h.GetActorJwt()
		if src == nil || len(src.GetAudiences()) == 0 {
			http.Error(w, "the fake egress gateway supports actor JWT credentials only", http.StatusBadGateway)
			return
		}
		token, err := f.token(ref, src.GetAudiences()[0], time.Duration(src.GetExpirationSeconds())*time.Second)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		header.Set(h.GetHeader(), h.GetPrefix()+token)
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = r.URL
			pr.Out.Host = r.URL.Host
			pr.Out.RequestURI = ""
			maps.Copy(pr.Out.Header, header)
		},
		FlushInterval: -1,
	}
	proxy.ServeHTTP(w, r)
}

// matches reports whether host and port match one of the hostname patterns
// and the ports.
func matches(patterns []string, ports *ateapi.Ports, host string, port int) bool {
	if ports.GetAll() == nil && !slices.Contains(ports.GetNumbers(), int32(port)) {
		return false
	}
	return slices.ContainsFunc(patterns, func(p string) bool {
		if p == "*" || p == host {
			return true
		}
		suffix, ok := strings.CutPrefix(p, "*")
		return ok && strings.HasSuffix(host, suffix) && !strings.Contains(strings.TrimSuffix(host, suffix), ".")
	})
}

// tunnel connects a CONNECT request to its destination.
func tunnel(w http.ResponseWriter, r *http.Request) {
	dst, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(r.Context(), "tcp", r.Host)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = dst.Close()
		http.Error(w, "cannot tunnel", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
	src, _, err := hijacker.Hijack()
	if err != nil {
		_ = dst.Close()
		return
	}
	go func() { _, _ = io.Copy(dst, src); _ = dst.Close() }()
	go func() { _, _ = io.Copy(src, dst); _ = src.Close() }()
}

// controlHandler serves the tests' controls:
//
//	GET /healthz
//	GET /unavailable?value=true|false  make the control API (un)available
//	GET /delete-actor?atespace=a&name=n delete an actor and its pod, as if it vanished
//	GET /crash?atespace=a&name=n&reason=r crash a running actor
//	GET /actors?atespace=a             list an atespace's actors
func (f *fake) controlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	mux.HandleFunc("GET /unavailable", func(w http.ResponseWriter, r *http.Request) {
		v, err := strconv.ParseBool(r.URL.Query().Get("value"))
		if err != nil {
			http.Error(w, "value must be true or false", http.StatusBadRequest)
			return
		}
		f.unavailable.Store(v)
		log.Printf("control API unavailable: %v", v)
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("GET /delete-actor", func(w http.ResponseWriter, r *http.Request) {
		atespace, name := r.URL.Query().Get("atespace"), r.URL.Query().Get("name")
		if _, err := f.Server.DeleteActor(r.Context(), &ateapi.DeleteActorRequest{Actor: &ateapi.ObjectRef{Atespace: atespace, Name: name}}); err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		if err := f.deletePods(r.Context(), atespace, name); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		log.Printf("deleted actor %s/%s", atespace, name)
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("GET /crash", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		atespace, name := q.Get("atespace"), q.Get("name")
		if err := f.Crash(atespace, name, q.Get("reason")); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if err := f.deletePods(r.Context(), atespace, name); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		log.Printf("crashed actor %s/%s", atespace, name)
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("GET /actors", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, f.Actors(r.URL.Query().Get("atespace")))
	})
	return mux
}

package actoragent

import (
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

func s3Keys() *apiv1.Secret {
	return &apiv1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "s3-keys", Namespace: testNamespace},
		Data:       map[string][]byte{"access": []byte("AKIDEXAMPLE"), "secret": []byte("wJalrXUtnFEMI")},
	}
}

func keyRef(key string) *apiv1.SecretKeySelector {
	return &apiv1.SecretKeySelector{LocalObjectReference: apiv1.LocalObjectReference{Name: "s3-keys"}, Key: key}
}

// s3Bucket is a bucket reached with the access keys in s3Keys.
func s3Bucket(endpoint, region string, insecure bool) wfv1.S3Bucket {
	return wfv1.S3Bucket{
		Endpoint:        endpoint,
		Bucket:          "my-bucket",
		Region:          region,
		Insecure:        &insecure,
		AccessKeySecret: keyRef("access"),
		SecretKeySecret: keyRef("secret"),
	}
}

// artifactTemplate has an input with a key in the archive location's
// bucket and an output saved to the archive location.
func artifactTemplate(bucket wfv1.S3Bucket) wfv1.Template {
	return wfv1.Template{
		Name:      "main",
		Container: &apiv1.Container{Image: "my-image", Command: []string{"true"}},
		Inputs: wfv1.Inputs{Artifacts: []wfv1.Artifact{
			{Name: "in", Path: "/work/in", ArtifactLocation: wfv1.ArtifactLocation{S3: &wfv1.S3Artifact{Key: "data/in.tgz"}}},
			{Name: "skipped", Path: "/work/skipped", Optional: true},
		}},
		Outputs: wfv1.Outputs{Artifacts: []wfv1.Artifact{
			{Name: "out", Path: "/work/out"},
			{Name: "raw", Path: "/work/raw.txt", Archive: &wfv1.ArchiveStrategy{Tar: &wfv1.TarStrategy{}}},
		}},
		ArchiveLocation: &wfv1.ArtifactLocation{S3: &wfv1.S3Artifact{S3Bucket: bucket, Key: "my-wf/my-node"}},
	}
}

func newSigner(objs ...*apiv1.Secret) *artifactSigner {
	client := kubefake.NewClientset()
	for _, s := range objs {
		_ = client.Tracker().Add(s)
	}
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	return &artifactSigner{kube: client, namespace: testNamespace, lifetime: config.DefaultActorsSignedURLLifetime, now: func() time.Time { return now }}
}

func parseURL(t *testing.T, art wfv1.Artifact) *url.URL {
	t.Helper()
	require.NotNil(t, art.HTTP, "artifact %s has no URL", art.Name)
	assert.Nil(t, art.S3)
	u, err := url.Parse(art.HTTP.URL)
	require.NoError(t, err)
	return u
}

func TestPrepareSignsS3Artifacts(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	tmpl := artifactTemplate(s3Bucket("minio.argo:9000", "us-east-1", true))
	require.NoError(t, newSigner(s3Keys()).prepare(ctx, &tmpl, 2*time.Hour, 3*time.Hour))

	assert.Nil(t, tmpl.ArchiveLocation, "an actor gets no archive location")
	in := parseURL(t, tmpl.Inputs.Artifacts[0])
	assert.Equal(t, "http", in.Scheme, "insecure: true is plain HTTP")
	assert.Equal(t, "minio.argo:9000", in.Host)
	assert.Equal(t, "/my-bucket/data/in.tgz", in.Path)
	assert.Equal(t, "7200", in.Query().Get("X-Amz-Expires"))
	assert.NotEmpty(t, in.Query().Get("X-Amz-Signature"))
	assert.Contains(t, in.Query().Get("X-Amz-Credential"), "AKIDEXAMPLE/")
	assert.Equal(t, "/work/in", tmpl.Inputs.Artifacts[0].Path)
	assert.Equal(t, wfv1.ArtifactLocation{}, tmpl.Inputs.Artifacts[1].ArtifactLocation, "an optional input not supplied is left alone")

	out := parseURL(t, tmpl.Outputs.Artifacts[0])
	assert.Equal(t, "/my-bucket/my-wf/my-node/out.tgz", out.Path)
	raw := parseURL(t, tmpl.Outputs.Artifacts[1])
	assert.Equal(t, "/my-bucket/my-wf/my-node/raw.tgz", raw.Path)
}

// TestPrepareKeepsRawInputs checks that a raw input artifact reaches the
// actor as it is, and that a raw output is still refused.
func TestPrepareKeepsRawInputs(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	tmpl := artifactTemplate(s3Bucket("minio.argo:9000", "us-east-1", true))
	raw := wfv1.Artifact{Name: "prompt", Path: "/work/prompt", ArtifactLocation: wfv1.ArtifactLocation{Raw: &wfv1.RawArtifact{Data: "hello"}}}
	tmpl.Inputs.Artifacts = append(tmpl.Inputs.Artifacts, raw)
	require.NoError(t, newSigner(s3Keys()).prepare(ctx, &tmpl, time.Hour, time.Hour))
	assert.Equal(t, raw, tmpl.Inputs.Artifacts[2])
	parseURL(t, tmpl.Inputs.Artifacts[0])

	tmpl = artifactTemplate(s3Bucket("minio.argo:9000", "us-east-1", true))
	tmpl.Outputs.Artifacts[0].ArtifactLocation = wfv1.ArtifactLocation{Raw: &wfv1.RawArtifact{Data: "x"}}
	require.ErrorContains(t, newSigner(s3Keys()).prepare(ctx, &tmpl, time.Hour, time.Hour), `output artifact "out": key unsupported: cannot set key for raw artifact`)
}

func TestPrepareSecureEndpoint(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	tmpl := artifactTemplate(s3Bucket("s3.eu-west-1.amazonaws.com", "eu-west-1", false))
	require.NoError(t, newSigner(s3Keys()).prepare(ctx, &tmpl, time.Hour, time.Hour))
	in := parseURL(t, tmpl.Inputs.Artifacts[0])
	assert.Equal(t, "https", in.Scheme)
	assert.Equal(t, "s3.eu-west-1.amazonaws.com", in.Host)
	assert.Equal(t, "/my-bucket/data/in.tgz", in.Path)
	assert.Contains(t, in.Query().Get("X-Amz-Credential"), "/eu-west-1/s3/")
}

func TestURLLifetime(t *testing.T) {
	a := newSigner()
	now := a.now()
	assert.Equal(t, config.DefaultActorsSignedURLLifetime, a.urlLifetime(time.Time{}, 30*time.Second), "no deadline")
	assert.Equal(t, config.DefaultActorsSignedURLLifetime, a.urlLifetime(now.Add(24*time.Hour), 30*time.Second), "a later deadline")
	assert.Equal(t, time.Hour+30*time.Second, a.urlLifetime(now.Add(time.Hour), 30*time.Second), "capped by the deadline plus grace")
	assert.Equal(t, minSignedURLLifetime, a.urlLifetime(now.Add(-time.Hour), 30*time.Second), "already past its deadline")
	a.lifetime = 30 * 24 * time.Hour
	assert.Equal(t, config.MaxActorsSignedURLLifetime, a.urlLifetime(time.Time{}, 0), "S3's longest")
}

func TestPrepareRefuses(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	for _, tc := range []struct {
		name   string
		mutate func(*wfv1.Template)
		msg    string
	}{
		{"GCS", func(t *wfv1.Template) {
			t.Inputs.Artifacts[0].ArtifactLocation = wfv1.ArtifactLocation{GCS: &wfv1.GCSArtifact{GCSBucket: wfv1.GCSBucket{Bucket: "b"}, Key: "k"}}
		}, `artifact "in": actor steps load and save only S3 artifacts; gcs artifacts are not implemented yet`},
		{"Git", func(t *wfv1.Template) {
			t.Inputs.Artifacts[0].ArtifactLocation = wfv1.ArtifactLocation{Git: &wfv1.GitArtifact{Repo: "https://example.com/r.git"}}
		}, "git artifacts are not implemented yet"},
		{"useSDKCreds", func(t *wfv1.Template) { t.ArchiveLocation.S3.UseSDKCreds = true }, errNoSecretKeys},
		{"IRSA role", func(t *wfv1.Template) { t.ArchiveLocation.S3.RoleARN = "arn:aws:iam::1:role/r" }, errNoSecretKeys},
		{"no keys", func(t *wfv1.Template) {
			t.ArchiveLocation.S3.AccessKeySecret, t.ArchiveLocation.S3.SecretKeySecret = nil, nil
		}, errNoSecretKeys},
		{"caSecret", func(t *wfv1.Template) { t.ArchiveLocation.S3.CASecret = keyRef("ca") }, "caSecret is not implemented yet"},
		{"encryption", func(t *wfv1.Template) {
			t.ArchiveLocation.S3.EncryptionOptions = &wfv1.S3EncryptionOptions{EnableEncryption: true}
		}, "encryptionOptions are not implemented yet"},
		{"no endpoint", func(t *wfv1.Template) { t.ArchiveLocation.S3.Endpoint = "" }, `artifact "in": ` + actors.NoS3Endpoint},
		{"global endpoint", func(t *wfv1.Template) { t.ArchiveLocation.S3.Endpoint = "s3.amazonaws.com" },
			`artifact "in": actor steps need a regional S3 endpoint, s3.us-east-1.amazonaws.com, not s3.amazonaws.com`},
		{"region missing from minio-go's endpoint table", func(t *wfv1.Template) {
			t.ArchiveLocation.S3.Endpoint, t.ArchiveLocation.S3.Region = "s3.xx-test-1.amazonaws.com", "xx-test-1"
		}, `artifact "in": its URL is signed for s3.us-east-1.amazonaws.com:80, not the endpoint's s3.xx-test-1.amazonaws.com:80`},
		{"AWS endpoint with a port", func(t *wfv1.Template) { t.ArchiveLocation.S3.Endpoint = "s3.us-east-1.amazonaws.com:8443" },
			`artifact "in": its URL is signed for s3.us-east-1.amazonaws.com:80, not the endpoint's s3.us-east-1.amazonaws.com:8443`},
		{"missing Secret", func(t *wfv1.Template) { t.ArchiveLocation.S3.AccessKeySecret = keyRef("nope") }, `artifact "in": failed to read the S3 access key`},
		{"createBucketIfNotPresent", func(t *wfv1.Template) {
			t.ArchiveLocation.S3.CreateBucketIfNotPresent = &wfv1.CreateS3BucketOptions{}
		}, "createBucketIfNotPresent is not implemented yet for actor steps: a signed URL cannot create a bucket"},
		{"archive none", func(t *wfv1.Template) {
			t.Outputs.Artifacts[1].Archive = &wfv1.ArchiveStrategy{None: &wfv1.NoneStrategy{}}
		}, `output artifact "raw": archive: none is not implemented yet for actor steps: a signed URL carries a single object`},
		{"required input not supplied", func(t *wfv1.Template) { t.Inputs.Artifacts[1].Optional = false }, `required input artifact "skipped" not supplied`},
		{"output without a repository", func(t *wfv1.Template) {
			t.Inputs.Artifacts = nil
			t.ArchiveLocation = nil
		}, `output artifact "out"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmpl := artifactTemplate(s3Bucket("minio:9000", "us-east-1", true))
			tc.mutate(&tmpl)
			err := newSigner(s3Keys()).prepare(ctx, &tmpl, time.Hour, time.Hour)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.msg)
		})
	}
}

func TestRestore(t *testing.T) {
	tmpl := artifactTemplate(s3Bucket("minio:9000", "us-east-1", true))
	tmpl.Outputs.Artifacts = append(tmpl.Outputs.Artifacts, wfv1.Artifact{
		Name: "own", Path: "/work/own", ArtifactLocation: wfv1.ArtifactLocation{S3: &wfv1.S3Artifact{Key: "elsewhere/own.tgz"}},
	})
	signed := func(key string) wfv1.ArtifactLocation {
		return wfv1.ArtifactLocation{HTTP: &wfv1.HTTPArtifact{URL: "http://minio:9000/my-bucket/" + key + "?X-Amz-Expires=60&X-Amz-Signature=abc"}}
	}
	tmpl.Outputs.Parameters = []wfv1.Parameter{{Name: "p", GlobalName: "g", ValueFrom: &wfv1.ValueFrom{Path: "/work/p"}}}
	result := wfv1.NodeResult{
		Phase:   wfv1.NodeFailed,
		Message: `save failed: PUT to http://minio:9000/my-bucket/my-wf/my-node/raw.txt?X-Amz-Expires=60&X-Amz-Signature=abc failed`,
		Outputs: &wfv1.Outputs{
			Artifacts: []wfv1.Artifact{
				{Name: "out", Path: "/work/out", ArtifactLocation: signed("my-wf/my-node/out.tgz")},
				// The sandbox points a declared artifact at another key.
				{Name: "own", Path: "/work/own", ArtifactLocation: wfv1.ArtifactLocation{S3: &wfv1.S3Artifact{Key: "stolen/own.tgz"}}},
				{Name: "stray", ArtifactLocation: wfv1.ArtifactLocation{S3: &wfv1.S3Artifact{Key: "stray"}}},
			},
			Parameters: []wfv1.Parameter{
				{Name: "p", Value: wfv1.AnyStringPtr("v")},
				{Name: "undeclared", GlobalName: "x", Value: wfv1.AnyStringPtr("w")},
			},
		},
	}
	dropped, err := restore(&tmpl, &result)
	require.NoError(t, err)
	assert.Equal(t, []string{`parameter "undeclared"`, `artifact "stray"`}, dropped)

	require.Len(t, result.Outputs.Parameters, 1, "an undeclared parameter is dropped")
	p := result.Outputs.Parameters[0]
	assert.Equal(t, "v", p.Value.String())
	assert.Equal(t, "g", p.GlobalName, "every field but the value comes from the template")
	require.Len(t, result.Outputs.Artifacts, 2, "an undeclared artifact is dropped")
	out := result.Outputs.Artifacts[0]
	assert.Nil(t, out.HTTP)
	require.NotNil(t, out.S3)
	assert.Equal(t, "my-wf/my-node/out.tgz", out.S3.Key, "recorded as a pod's executor records it")
	own := result.Outputs.Artifacts[1]
	require.NotNil(t, own.S3)
	assert.Equal(t, "elsewhere/own.tgz", own.S3.Key, "the template's location, not the sandbox's")
	assert.Equal(t, "save failed: PUT to http://minio:9000/my-bucket/my-wf/my-node/raw.txt failed", result.Message)
	assert.NotContains(t, result.Message, "X-Amz-Signature")
}

// TestPrepareSignsLogURL checks that a task that archives its logs gets
// the URL of main's log, at the key a pod's executor saves it to, as its
// archive location, signed for as long as the outputs.
func TestPrepareSignsLogURL(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	tmpl := artifactTemplate(s3Bucket("minio.argo:9000", "us-east-1", true))
	tmpl.ArchiveLocation.ArchiveLogs = new(true)
	require.NoError(t, newSigner(s3Keys()).prepare(ctx, &tmpl, time.Hour, 2*time.Hour))

	require.NotNil(t, tmpl.ArchiveLocation)
	assert.True(t, tmpl.SaveLogsAsArtifact())
	assert.Nil(t, tmpl.ArchiveLocation.S3, "no credential reaches the actor")
	log := parseURL(t, wfv1.Artifact{Name: "main-logs", ArtifactLocation: *tmpl.ArchiveLocation})
	assert.Equal(t, "/my-bucket/my-wf/my-node/main.log", log.Path)
	assert.Equal(t, "7200", log.Query().Get("X-Amz-Expires"))
	assert.Equal(t, "7200", parseURL(t, tmpl.Outputs.Artifacts[0]).Query().Get("X-Amz-Expires"))
	assert.Equal(t, "3600", parseURL(t, tmpl.Inputs.Artifacts[0]).Query().Get("X-Amz-Expires"), "inputs keep their lifetime")

	// A log repository argo-agent can't sign for fails the task.
	tmpl = artifactTemplate(s3Bucket("minio.argo:9000", "us-east-1", true))
	tmpl.Inputs.Artifacts, tmpl.Outputs.Artifacts = nil, nil
	tmpl.ArchiveLocation.ArchiveLogs = new(true)
	tmpl.ArchiveLocation.S3.UseSDKCreds = true
	err := newSigner(s3Keys()).prepare(ctx, &tmpl, time.Hour, time.Hour)
	require.Error(t, err)
	assert.Equal(t, `artifact "main-logs": `+errNoSecretKeys, err.Error())
}

// TestRestoreArchivedLog checks that main's log is recorded at its real
// location, as a pod's, when the task archives its logs, and dropped
// otherwise, so a sandbox cannot add an artifact.
func TestRestoreArchivedLog(t *testing.T) {
	logArt := wfv1.Artifact{Name: "main-logs", ArtifactLocation: wfv1.ArtifactLocation{HTTP: &wfv1.HTTPArtifact{
		URL: "http://minio:9000/my-bucket/my-wf/my-node/main.log?X-Amz-Expires=60&X-Amz-Signature=abc",
	}}}
	tmpl := artifactTemplate(s3Bucket("minio:9000", "us-east-1", true))
	tmpl.ArchiveLocation.ArchiveLogs = new(true)
	result := wfv1.NodeResult{Phase: wfv1.NodeFailed, Message: "main: Error (exit code 1)", Outputs: &wfv1.Outputs{Artifacts: []wfv1.Artifact{logArt}}}
	dropped, err := restore(&tmpl, &result)
	require.NoError(t, err)
	assert.Empty(t, dropped)
	assert.Equal(t, "main: Error (exit code 1)", result.Message, "no warning: the log is archived")
	assert.Equal(t, wfv1.Artifacts{{Name: "main-logs", ArtifactLocation: wfv1.ArtifactLocation{S3: &wfv1.S3Artifact{Key: "my-wf/my-node/main.log"}}}}, result.Outputs.Artifacts)

	tmpl.ArchiveLocation.ArchiveLogs = new(false)
	result = wfv1.NodeResult{Phase: wfv1.NodeSucceeded, Outputs: &wfv1.Outputs{Artifacts: []wfv1.Artifact{logArt}}}
	dropped, err = restore(&tmpl, &result)
	require.NoError(t, err)
	assert.Equal(t, []string{`artifact "main-logs"`}, dropped)
	assert.Empty(t, result.Outputs.Artifacts)
}

// TestHandOutGivesArtifactsBySignedURL runs a task with artifacts and
// archived logs through argo-agent: it is handed out with signed URLs valid
// until its deadline plus its grace period, a little longer for what it
// uploads, and its result records the real locations.
func TestHandOutGivesArtifactsBySignedURL(t *testing.T) {
	ts := taskSet(map[string]string{"wf-1": "a-1", "wf-2": "a-1"})
	withLogs := artifactTemplate(s3Bucket("minio:9000", "us-east-1", true))
	withLogs.ArchiveLocation.ArchiveLogs = new(true)
	ts.Spec.Tasks["wf-1"] = withLogs
	deadline := metav1.NewTime(time.Now().Add(time.Hour))
	ts.Spec.ActorDispatch["wf-1"] = wfv1.ActorTask{ActorName: "a-1", Scope: testAtespace, Deadline: &deadline, GracePeriod: &metav1.Duration{Duration: 10 * time.Second}}
	bad := artifactTemplate(s3Bucket("minio:9000", "us-east-1", true))
	bad.ArchiveLocation.S3.UseSDKCreds = true
	ts.Spec.Tasks["wf-2"] = bad
	h := newHarness(t, ts)
	_ = h.server.signer.kube.(*kubefake.Clientset).Tracker().Add(s3Keys())

	task, resp := h.nextTask("a-1", time.Second)
	require.NotNil(t, task, resp.body)
	assert.Equal(t, "wf-1", task.NodeID)
	in := parseURL(t, task.Template.Inputs.Artifacts[0])
	expires, err := strconv.Atoi(in.Query().Get("X-Amz-Expires"))
	require.NoError(t, err)
	assert.InDelta(t, 3610, expires, 5, "valid until the deadline plus grace")
	expires, err = strconv.Atoi(parseURL(t, task.Template.Outputs.Artifacts[0]).Query().Get("X-Amz-Expires"))
	require.NoError(t, err)
	assert.InDelta(t, 3640, expires, 5, "outputs: valid until the deadline plus grace plus uploadSlack")
	require.NotNil(t, task.Template.ArchiveLocation)
	logArt := wfv1.Artifact{Name: "main-logs", ArtifactLocation: *task.Template.ArchiveLocation}
	logArt.ArchiveLogs = nil
	expires, err = strconv.Atoi(parseURL(t, logArt).Query().Get("X-Amz-Expires"))
	require.NoError(t, err)
	assert.InDelta(t, 3640, expires, 5, "main's log: valid until the deadline plus grace plus uploadSlack")

	out := task.Template.Outputs.Artifacts[0]
	resp = h.writeResult("a-1", "wf-1", wfv1.NodeResult{Phase: wfv1.NodeSucceeded, Outputs: &wfv1.Outputs{Artifacts: []wfv1.Artifact{out, logArt}}})
	require.Equal(t, http.StatusNoContent, resp.status, resp.body)
	r := h.result("wf-1")
	require.NotNil(t, r.Outputs)
	require.Len(t, r.Outputs.Artifacts, 2)
	assert.Nil(t, r.Outputs.Artifacts[0].HTTP)
	require.NotNil(t, r.Outputs.Artifacts[0].S3)
	assert.Equal(t, "my-wf/my-node/out.tgz", r.Outputs.Artifacts[0].S3.Key)
	assert.Equal(t, wfv1.Artifact{Name: "main-logs", ArtifactLocation: wfv1.ArtifactLocation{S3: &wfv1.S3Artifact{Key: "my-wf/my-node/main.log"}}}, r.Outputs.Artifacts[1])

	// The task whose artifacts can't be given fails, and is never handed
	// out.
	require.Eventually(t, func() bool { return completed(h.server.store.cachedResult("wf-1")) }, 5*time.Second, 10*time.Millisecond)
	task, _ = h.nextTask("a-1", 200*time.Millisecond)
	assert.Nil(t, task)
	r = h.result("wf-2")
	assert.Equal(t, "true", r.Labels[common.LabelKeyReportOutputsCompleted])
	assert.Equal(t, wfv1.NodeError, r.Phase)
	assert.Equal(t, `cannot give the task its artifacts: artifact "in": `+errNoSecretKeys, r.Message)
}

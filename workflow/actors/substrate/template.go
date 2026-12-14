package substrate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/ateapi"
)

// The layout of every actor, fixed by the driver.
const (
	// mainContainer runs `argoexec actor`, which runs the steps.
	mainContainer = "main"

	executorVolume = "argoexec"
	// executorMountPath is where the executor image is mounted, read-only.
	executorMountPath = "/argo-actor/exec"
	// executorBinary is argoexec in the executor image (Dockerfile).
	executorBinary = executorMountPath + "/bin/argoexec"

	infoVolume = "argo-actor-info"
	// infoMountPath holds the files Agent Substrate writes about the actor.
	infoMountPath = "/argo-actor/info"
	// nameFile holds the actor's name. argoexec reads it on every call,
	// because a forked or reverted actor's memory comes from another actor.
	nameFile = infoMountPath + "/name"
	// caBundleFile holds the egress gateway's certificate authority and the
	// public ones, for actors that reach hosts through https rules, which
	// the gateway intercepts. SSL_CERT_FILE points at it.
	caBundleFile = infoMountPath + "/" + caBundlePath
	caBundlePath = "ca-bundle.pem"

	tasksVolume = "argo-tasks"
	// tasksMountPath is the durable directory each task gets its files
	// beneath. It is in every snapshot.
	tasksMountPath = "/argo-tasks"

	// executorPort is where argoexec answers the wake-up probe.
	executorPort = 80
	// readyzPath is argoexec's wake-up probe.
	readyzPath = "/readyz"
	// wakeupTimeoutSeconds is how long a resume waits for the probe.
	wakeupTimeoutSeconds = 30

	// agentKeyPlaceholder in argoexec actor's --agent-url is replaced by the
	// agent key from the actor's name: actors are named
	// `<agent key>-<suffix>`, and they reach argo-agent at
	// `<agent key>.argo-agents.<namespace>.svc`, through the namespace's
	// headless Service argo-agents (actors.AgentService).
	agentKeyPlaceholder = "{agentKey}"

	// templateKeyVersion changes when the actor template the driver builds
	// changes in a way templateKey does not show, so new actors get a new
	// template.
	templateKeyVersion = 1
)

// templateKey is everything that makes two actors need different actor
// templates. Actors with the same key share one template, and the golden
// snapshot Agent Substrate builds for it.
type templateKey struct {
	Version       int      `json:"version"`
	Image         string   `json:"image"`
	CPUMillicores int64    `json:"cpuMillicores"`
	MemoryBytes   int64    `json:"memoryBytes"`
	ExecutorImage string   `json:"executorImage"`
	Command       []string `json:"command"`
	// TrustBundle mounts the egress gateway's certificate authority and
	// sets SSL_CERT_FILE, for https egress rules.
	TrustBundle bool `json:"trustBundle,omitempty"`
	// WorkerSelector selects the worker pools the actors run on; unset for
	// any.
	WorkerSelector map[string]string `json:"workerSelector,omitempty"`
}

// name is the actor template's name: a hash of the key.
func (k templateKey) name() string {
	data, err := json.Marshal(k) // map keys are sorted
	if err != nil {
		panic(err) // cannot fail: plain strings and numbers
	}
	sum := sha256.Sum256(data)
	return "argo-" + hex.EncodeToString(sum[:20])
}

// templateFor returns the actor template an actor created from image needs
// in namespace, sized by res where it sets a size and by the namespace's
// default size where it does not, on the worker pools pool selects
// (config.SubstrateConfig.WorkerSelectorFor).
func (r *Runtime) templateFor(namespace, image string, res actors.Resources, pool string) (*ateapi.ActorTemplate, error) {
	cpu, memory := r.cfg.Limits.Size(namespace, res.CPU, res.Memory)
	if cpu.Sign() <= 0 || memory.Sign() <= 0 {
		return nil, fmt.Errorf("actor size must be positive, got cpu %s and memory %s", cpu.String(), memory.String())
	}
	selector, err := r.substrate.WorkerSelectorFor(namespace, pool)
	if err != nil {
		return nil, err
	}
	key := templateKey{
		Version:        templateKeyVersion,
		Image:          image,
		CPUMillicores:  cpu.MilliValue(),
		MemoryBytes:    memory.Value(),
		ExecutorImage:  r.substrate.ExecutorImage,
		Command:        r.command(namespace),
		TrustBundle:    len(r.substrate.Egress) > 0,
		WorkerSelector: selector,
	}
	info := []*ateapi.SystemInfoDataSource{{
		ActorMetadata: &ateapi.ActorMetadataDataSource{Items: []*ateapi.ActorMetadataItem{
			{Field: ateapi.ActorMetadataField_ACTOR_METADATA_FIELD_NAME, Path: "name"},
		}},
	}}
	var env []*ateapi.EnvVar
	if key.TrustBundle {
		info = append(info, &ateapi.SystemInfoDataSource{TrustBundle: &ateapi.TrustBundleDataSource{
			Names: []string{"egress-mitm.ate.dev", "system-roots.ate.dev"},
			Path:  caBundlePath,
		}})
		env = append(env, &ateapi.EnvVar{Name: "SSL_CERT_FILE", Value: caBundleFile})
	}
	var workerSelector *ateapi.Selector
	if len(selector) > 0 {
		workerSelector = &ateapi.Selector{MatchLabels: selector}
	}
	return &ateapi.ActorTemplate{
		Metadata:       &ateapi.ResourceMetadata{Name: key.name()},
		WorkerSelector: workerSelector,
		Containers: []*ateapi.Container{{
			Name:    mainContainer,
			Image:   image,
			Command: key.Command,
			Env:     env,
			WakeupProbe: &ateapi.WakeupProbe{
				HttpGet:        &ateapi.HttpGetAction{Path: readyzPath, Port: executorPort},
				TimeoutSeconds: wakeupTimeoutSeconds,
			},
			VolumeMounts: []*ateapi.VolumeMount{
				{Name: executorVolume, MountPath: executorMountPath},
				{Name: infoVolume, MountPath: infoMountPath},
				{Name: tasksVolume, MountPath: tasksMountPath},
			},
		}},
		Volumes: []*ateapi.Volume{
			{Name: executorVolume, Image: &ateapi.ImageVolumeSource{Reference: key.ExecutorImage}},
			{Name: infoVolume, SystemInfo: &ateapi.SystemInfoVolumeSource{DataSources: info}},
			{Name: tasksVolume, DurableDir: &ateapi.DurableDirVolumeSource{}},
		},
		// A resume restores memory and processes as well as files, so the
		// next step finds the actor as the last one left it.
		SnapshotConfig: &ateapi.SnapshotConfig{PreferredFidelity: ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY},
		Resources: &ateapi.ResourceRequirements{Limits: &ateapi.Resources{
			CpuMillicores: key.CPUMillicores,
			MemoryBytes:   key.MemoryBytes,
		}},
	}, nil
}

// command is argoexec's command line in namespace's actors.
func (r *Runtime) command(namespace string) []string {
	agentURL := "http://" + net.JoinHostPort(actors.AgentHost(agentKeyPlaceholder, namespace, r.substrate.GetClusterDomain()), strconv.Itoa(int(actors.AgentPort)))
	return []string{
		executorBinary, "actor",
		"--agent-url=" + agentURL,
		"--name-file=" + nameFile,
		fmt.Sprintf("--listen=:%d", executorPort),
		"--tasks-dir=" + tasksMountPath,
	}
}

// maxNameLength is the longest Agent Substrate resource name (a DNS label).
const maxNameLength = 63

// forkTagName is the name of the tag an actor forked from another actor is
// created from.
func forkTagName(actor string) string {
	if name := actor + "-fork"; len(name) <= maxNameLength {
		return name
	}
	sum := sha256.Sum256([]byte(actor))
	return strings.TrimRight(actor[:maxNameLength-len("-fork-")-16], "-") + "-fork-" + hex.EncodeToString(sum[:8])
}

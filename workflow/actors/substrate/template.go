package substrate

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"strconv"

	"google.golang.org/protobuf/proto"

	"github.com/argoproj/argo-workflows/v4/config"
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
	// nameFile holds the actor's name. Agent Substrate writes it, so it
	// names the actor even when its memory comes from another actor's
	// snapshot.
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
	// wakeupTimeoutSeconds is how long a resume waits for the probe.
	wakeupTimeoutSeconds = 30
)

// templateName is the name of the actor template t: a hash of the rest of it.
// Actors that need the same template share it, and the golden snapshot Agent
// Substrate builds for it, and a driver that builds templates differently
// gives new actors new ones.
func templateName(t *ateapi.ActorTemplate) (string, error) {
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(t)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "argo-" + hex.EncodeToString(sum[:20]), nil
}

// templateFor returns the actor template, in atespace, that an actor created
// from image needs: sized by res where it sets a size and by
// config.DefaultActorSize where it does not, on the workers
// actors.substrate.workerSelector selects. The atespace is the workflow's
// namespace, which argo-agent's address names.
func (r *Runtime) templateFor(atespace, image string, res actors.Resources) (*ateapi.ActorTemplate, error) {
	size := config.DefaultActorSize()
	cpu, memory := res.CPU, res.Memory
	if cpu.IsZero() {
		cpu = *size.CPU
	}
	if memory.IsZero() {
		memory = *size.Memory
	}
	if cpu.Sign() <= 0 || memory.Sign() <= 0 {
		return nil, fmt.Errorf("actor size must be positive, got cpu %s and memory %s", cpu.String(), memory.String())
	}
	selector := r.substrate.WorkerSelector
	trustBundle := len(r.substrate.Egress) > 0
	info := []*ateapi.SystemInfoDataSource{{
		ActorMetadata: &ateapi.ActorMetadataDataSource{Items: []*ateapi.ActorMetadataItem{
			{Field: ateapi.ActorMetadataField_ACTOR_METADATA_FIELD_NAME, Path: "name"},
		}},
	}}
	var env []*ateapi.EnvVar
	if trustBundle {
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
	t := &ateapi.ActorTemplate{
		Metadata:       &ateapi.ResourceMetadata{Atespace: atespace},
		WorkerSelector: workerSelector,
		Containers: []*ateapi.Container{{
			Name:    mainContainer,
			Image:   image,
			Command: r.command(atespace, trustBundle),
			Env:     env,
			WakeupProbe: &ateapi.WakeupProbe{
				HttpGet:        &ateapi.HttpGetAction{Path: actors.ReadyzPath, Port: executorPort},
				TimeoutSeconds: wakeupTimeoutSeconds,
			},
			VolumeMounts: []*ateapi.VolumeMount{
				{Name: executorVolume, MountPath: executorMountPath},
				{Name: infoVolume, MountPath: infoMountPath},
				{Name: tasksVolume, MountPath: tasksMountPath},
			},
		}},
		Volumes: []*ateapi.Volume{
			{Name: executorVolume, Image: &ateapi.ImageVolumeSource{Reference: r.substrate.ExecutorImage}},
			{Name: infoVolume, SystemInfo: &ateapi.SystemInfoVolumeSource{DataSources: info}},
			{Name: tasksVolume, DurableDir: &ateapi.DurableDirVolumeSource{}},
		},
		// Memory and processes as well as files, so the next step finds the
		// actor as the last one left it. This is the most a snapshot may
		// keep: Agent Substrate keeps less when it can't capture them.
		SnapshotConfig: &ateapi.SnapshotConfig{PreferredFidelity: ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY},
		Resources: &ateapi.ResourceRequirements{Limits: &ateapi.Resources{
			CpuMillicores: cpu.MilliValue(),
			MemoryBytes:   memory.Value(),
		}},
	}
	name, err := templateName(t)
	if err != nil {
		return nil, fmt.Errorf("name the actor template: %w", err)
	}
	t.Metadata.Name = name
	return t, nil
}

// command is argoexec's command line in namespace's actors. With
// trustBundle, the actor trusts caBundleFile (SSL_CERT_FILE), which the
// executor then protects from the steps' input artifacts.
func (r *Runtime) command(namespace string, trustBundle bool) []string {
	agentURL := "http://" + net.JoinHostPort(actors.AgentHost(actors.AgentKeyPlaceholder, namespace, r.substrate.GetClusterDomain()), strconv.Itoa(int(actors.AgentPort)))
	cmd := []string{
		executorBinary, "actor",
		"--agent-url=" + agentURL,
		"--name-file=" + nameFile,
		fmt.Sprintf("--listen=:%d", executorPort),
		"--tasks-dir=" + tasksMountPath,
	}
	if trustBundle {
		cmd = append(cmd, "--ca-bundle="+caBundleFile)
	}
	return cmd
}

// forkTagName is the name of the tag an actor forked from another actor is
// created from.
func forkTagName(actor string) string { return actor + "-fork" }

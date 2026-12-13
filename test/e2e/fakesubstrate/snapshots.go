package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"strconv"
	"sync"

	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/ateapi"
)

// snapshots keeps a tar of /work for each snapshot generation of each
// actor and for each tag, and the tar an actor's next pod restores. A nil
// tar means /work did not exist.
type snapshots struct {
	mu      sync.Mutex
	byGen   map[actorRef]map[int64][]byte
	byTag   map[actorRef][]byte
	pending map[actorRef][]byte
}

func newSnapshots() *snapshots {
	return &snapshots{byGen: map[actorRef]map[int64][]byte{}, byTag: map[actorRef][]byte{}, pending: map[actorRef][]byte{}}
}

func (s *snapshots) forget(ref actorRef) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byGen, ref)
	delete(s.pending, ref)
}

// restoreDir is where an actor pod finds the tar of /work to restore.
const restoreDir = "/fake-substrate-restore"

// SuspendActor snapshots the actor, keeping a tar of its /work for the
// snapshot's generation.
func (f *fake) SuspendActor(ctx context.Context, req *ateapi.SuspendActorRequest) (*ateapi.SuspendActorResponse, error) {
	ref := actorRef{req.GetActor().GetAtespace(), req.GetActor().GetName()}
	work, captured := f.captureWork(ctx, ref)
	resp, err := f.Server.SuspendActor(ctx, req)
	if err != nil || !captured {
		return resp, err
	}
	gen := int64(resp.GetActor().GetStatus().GetLastAssignedGeneration())
	f.snaps.mu.Lock()
	if f.snaps.byGen[ref] == nil {
		f.snaps.byGen[ref] = map[int64][]byte{}
	}
	f.snaps.byGen[ref][gen] = work
	f.snaps.mu.Unlock()
	return resp, nil
}

// RevertActor reverts the actor, and replaces its pod with one that
// restores /work as it was at the snapshot reverted to.
func (f *fake) RevertActor(ctx context.Context, req *ateapi.RevertActorRequest) (*ateapi.RevertActorResponse, error) {
	resp, err := f.Server.RevertActor(ctx, req)
	if err != nil {
		return nil, err
	}
	ref := actorRef{req.GetActor().GetAtespace(), req.GetActor().GetName()}
	gen := latestGeneration(resp.GetActor())
	f.snaps.mu.Lock()
	work, ok := f.snaps.byGen[ref][gen]
	if ok {
		f.snaps.pending[ref] = work
	}
	f.snaps.mu.Unlock()
	if !ok {
		log.Printf("actor %s/%s reverted to generation %d, of which /work was not captured", ref.atespace, ref.name, gen)
	}
	if err := f.deletePods(ctx, ref.atespace, ref.name); err != nil {
		log.Printf("failed to delete the pod of reverted actor %s/%s: %v", ref.atespace, ref.name, err)
	}
	return resp, nil
}

// CreateTag tags the source actor's snapshot, keeping the tar of /work
// that snapshot has.
func (f *fake) CreateTag(ctx context.Context, req *ateapi.CreateTagRequest) (*ateapi.Tag, error) {
	tag, err := f.Server.CreateTag(ctx, req)
	if err != nil {
		return nil, err
	}
	src := actorRef{req.GetTag().GetSourceActor().GetAtespace(), req.GetTag().GetSourceActor().GetName()}
	if src.atespace == "" {
		src.atespace = req.GetTag().GetMetadata().GetAtespace()
	}
	gen := latestGeneration(f.Actor(src.atespace, src.name))
	f.snaps.mu.Lock()
	if work, ok := f.snaps.byGen[src][gen]; ok {
		f.snaps.byTag[actorRef{tag.GetMetadata().GetAtespace(), tag.GetMetadata().GetName()}] = work
	}
	f.snaps.mu.Unlock()
	return tag, nil
}

// CreateActor creates the actor; one created from a tag gets the tag's
// /work when its pod starts.
func (f *fake) CreateActor(ctx context.Context, req *ateapi.CreateActorRequest) (*ateapi.Actor, error) {
	a, err := f.Server.CreateActor(ctx, req)
	if err != nil || req.GetActor().GetSourceTag() == nil {
		return a, err
	}
	tag := req.GetActor().GetSourceTag()
	f.snaps.mu.Lock()
	if work, ok := f.snaps.byTag[actorRef{tag.GetAtespace(), tag.GetName()}]; ok {
		f.snaps.pending[actorRef{a.GetMetadata().GetAtespace(), a.GetMetadata().GetName()}] = work
	}
	f.snaps.mu.Unlock()
	return a, nil
}

func latestGeneration(a *ateapi.Actor) int64 {
	var gen int64
	for _, snap := range a.GetStatus().GetSnapshots() {
		gen = max(gen, int64(snap.GetGeneration()))
	}
	return gen
}

// captureWork tars /work in the actor's running pod. It reports false if
// the actor has no running pod.
func (f *fake) captureWork(ctx context.Context, ref actorRef) ([]byte, bool) {
	pods, err := f.kube.CoreV1().Pods(f.opts.namespace).List(ctx, metav1.ListOptions{LabelSelector: actorSelector(ref.atespace, ref.name)})
	if err != nil {
		log.Printf("failed to list the pods of actor %s/%s: %v", ref.atespace, ref.name, err)
		return nil, false
	}
	for _, p := range pods.Items {
		if p.DeletionTimestamp != nil || p.Status.Phase != apiv1.PodRunning {
			continue
		}
		out, err := f.exec(ctx, &p, "sh", "-c", "if [ -d /work ]; then tar -C / -cf - work; fi")
		if err != nil {
			log.Printf("failed to tar /work of actor %s/%s: %v", ref.atespace, ref.name, err)
			return nil, false
		}
		if len(out) == 0 {
			return nil, true
		}
		return out, true
	}
	return nil, false
}

func (f *fake) exec(ctx context.Context, pod *apiv1.Pod, command ...string) ([]byte, error) {
	req := f.kube.CoreV1().RESTClient().Post().Resource("pods").Namespace(pod.Namespace).Name(pod.Name).SubResource("exec").
		VersionedParams(&apiv1.PodExecOptions{Container: pod.Spec.Containers[0].Name, Command: command, Stdout: true, Stderr: true}, scheme.ParameterCodec)
	executor, err := remotecommand.NewSPDYExecutor(f.restConfig, "POST", req.URL())
	if err != nil {
		return nil, err
	}
	var stdout, stderr bytes.Buffer
	if err := executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &stdout, Stderr: &stderr}); err != nil {
		return nil, fmt.Errorf("%w: %s", err, stderr.String())
	}
	return stdout.Bytes(), nil
}

// restoreWork makes the pod restore the /work the actor's next pod must
// have, if any: from a ConfigMap, before the actor's command runs.
func (f *fake) restoreWork(ctx context.Context, ref actorRef, pod *apiv1.Pod) error {
	f.snaps.mu.Lock()
	work, ok := f.snaps.pending[ref]
	delete(f.snaps.pending, ref)
	f.snaps.mu.Unlock()
	if !ok {
		return nil
	}
	c := &pod.Spec.Containers[0]
	if len(c.Command) == 0 {
		return fmt.Errorf("actor %s/%s has no command to restore /work before", ref.atespace, ref.name)
	}
	cm, err := f.kube.CoreV1().ConfigMaps(f.opts.namespace).Create(ctx, &apiv1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "actor-work-", Labels: pod.Labels},
		BinaryData: map[string][]byte{"work.tar": work},
	}, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("failed to store the /work of actor %s/%s: %w", ref.atespace, ref.name, err)
	}
	script := "rm -rf /work; if [ -s " + restoreDir + "/work.tar ]; then tar -C / -xf " + restoreDir + "/work.tar; fi; exec \"$0\" \"$@\""
	c.Args = append(append([]string{}, c.Command[1:]...), c.Args...)
	c.Command = []string{"sh", "-c", script, c.Command[0]}
	c.VolumeMounts = append(c.VolumeMounts, apiv1.VolumeMount{Name: "fake-substrate-restore", MountPath: restoreDir, ReadOnly: true})
	pod.Spec.Volumes = append(pod.Spec.Volumes, apiv1.Volume{Name: "fake-substrate-restore", VolumeSource: apiv1.VolumeSource{
		ConfigMap: &apiv1.ConfigMapVolumeSource{LocalObjectReference: apiv1.LocalObjectReference{Name: cm.Name}},
	}})
	log.Printf("actor %s/%s restores /work (%s bytes)", ref.atespace, ref.name, strconv.Itoa(len(work)))
	return nil
}

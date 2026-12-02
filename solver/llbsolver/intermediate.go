package llbsolver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"sync"

	"github.com/moby/buildkit/cache"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/exporter"
	exptypes "github.com/moby/buildkit/exporter/containerimage/exptypes"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/solver"
	"github.com/moby/buildkit/util/bklog"
	"github.com/moby/buildkit/worker"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/pkg/errors"
)

// setupIntermediateImages parses the "intermediate-images" frontend opt and, if
// enabled, wires up a refAccumulator and per-step export function on the job.
// It returns a cleanup function to release accumulated refs (nil if not enabled).
func (s *Solver) setupIntermediateImages(ctx context.Context, frontendOpt map[string]string, exp ExporterRequest, sessionID string, j *solver.Job) func() {
	v, ok := frontendOpt["intermediate-images"]
	if !ok {
		return nil
	}
	enabled, _ := strconv.ParseBool(v)
	if !enabled && v != "docker-stream" {
		return nil
	}
	stream := v == "docker-stream"
	ociPush := false
	for _, expi := range exp.Exporters {
		if expi.Type() == client.ExporterOCI && expi.Attrs()["tar"] == "false" {
			ociPush = true
			break
		}
	}
	acc := &refAccumulator{batchExport: !ociPush}
	bklog.G(ctx).Debugf("intermediate-images enabled: stream=%v ociPush=%v sessionID=%s", stream, ociPush, sessionID)
	j.SetValue(solver.KeyIntermediateImageAccumulator, acc)
	j.SetValue(solver.KeyIntermediateImageExporter, s.makeIntermediateExporter(sessionID, acc, stream, ociPush))
	return func() { acc.release(context.WithoutCancel(ctx)) }
}

// stepInfo holds the per-step data captured during Docker-stream intermediate
// export. It mirrors the descriptor structure produced by the OCI batch path so
// both paths converge on ExporterIntermediateImageDescriptorsKey.
type stepInfo struct {
	desc    ocispecs.Descriptor // decoded from ExporterImageDescriptorKey; internal annotation stripped
	config  string              // ExporterImageConfigDigestKey value
	command string              // from ref.GetDescription(), "mount / from exec " prefix stripped
}

// refAccumulator collects cloned ImmutableRefs from per-step exec results so
// they can be passed to exporters as a batch via ExportBuildInfo.IntermediateImages.
// In ociPush mode batchExport is false: refs are retained only for cleanup,
// since each step's blobs were already pushed to the OCI dir store per-step.
type refAccumulator struct {
	mu          sync.Mutex
	refs        []cache.ImmutableRef
	steps       []stepInfo // parallel to refs; filled by setStep in stream mode
	batchExport bool
}

func (a *refAccumulator) add(ref cache.ImmutableRef) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refs = append(a.refs, ref)
	a.steps = append(a.steps, stepInfo{}) // placeholder; filled by setStep
	return len(a.refs) - 1
}

func (a *refAccumulator) setStep(idx int, si stepInfo) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if idx >= 0 && idx < len(a.steps) {
		a.steps[idx] = si
	}
}

func (a *refAccumulator) stepList() []stepInfo {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]stepInfo, len(a.steps))
	copy(out, a.steps)
	return out
}

func (a *refAccumulator) list() []cache.ImmutableRef {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.batchExport {
		return nil
	}
	out := make([]cache.ImmutableRef, len(a.refs))
	copy(out, a.refs)
	return out
}

func (a *refAccumulator) release(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, ref := range a.refs {
		ref.Release(ctx)
	}
	a.refs = nil
}

func (s *Solver) makeIntermediateExporter(sessionID string, acc *refAccumulator, stream, ociPush bool) worker.IntermediateImageExportFunc {
	return func(ctx context.Context, ref cache.ImmutableRef, sg session.Group) error {
		bklog.G(ctx).Debugf("intermediate-images: export func called ref=%s stream=%v ociPush=%v", ref.ID(), stream, ociPush)

		// In ociPush mode, push each step's image blobs to the client's OCI
		// directory content store immediately after the step completes, then
		// signal index.json update via store.Update(). We add to acc only for
		// ref lifetime management; list() returns nil in this mode so the
		// final exporter pass does not redundantly re-export blobs.
		if ociPush {
			idx := acc.add(ref.Clone())
			w, err := s.resolveWorker()
			if err != nil {
				return err
			}
			exp, err := w.Exporter(client.ExporterOCI, s.sm)
			if err != nil {
				return err
			}
			expi, err := exp.Resolve(ctx, client.ExporterIntermediateImagesID, map[string]string{"tar": "false"})
			if err != nil {
				return err
			}
			bi := exporter.ExportBuildInfo{
				SessionID:           sessionID,
				IntermediateStepIdx: &idx,
			}
			bklog.G(ctx).Debugf("intermediate-images: OCI per-step export ref=%s idx=%d", ref.ID(), idx)
			_, _, descref, err := expi.Export(ctx, &exporter.Source{Ref: ref}, bi)
			if descref != nil {
				descref.Release()
			}
			bklog.G(ctx).Debugf("intermediate-images: OCI per-step export done err=%v", err)
			return err
		}

		idx := acc.add(ref.Clone())
		if !stream {
			return nil
		}
		w, err := s.resolveWorker()
		if err != nil {
			return err
		}
		exp, err := w.Exporter(client.ExporterDocker, s.sm)
		if err != nil {
			return err
		}
		expi, err := exp.Resolve(ctx, client.ExporterIntermediateImagesID, map[string]string{})
		if err != nil {
			return err
		}
		src := &exporter.Source{Ref: ref}
		bi := exporter.ExportBuildInfo{SessionID: sessionID}
		bklog.G(ctx).Debugf("intermediate-images: calling Docker export for ref=%s sessionID=%s", ref.ID(), sessionID)
		resp, finalize, descref, err := expi.Export(ctx, src, bi)
		if descref != nil {
			descref.Release()
		}
		if err == nil && finalize != nil {
			err = finalize(ctx)
		}
		if err == nil {
			var si stepInfo
			if si, err = newStepInfo(ref, resp); err == nil {
				acc.setStep(idx, si)
			}
		}
		bklog.G(ctx).Debugf("intermediate-images: Docker export done err=%v", err)
		return err
	}
}

// newStepInfo captures the per-step data from a Docker-stream export response.
// Any missing or malformed piece is an error: this only runs when intermediate
// images were explicitly requested, so a silent gap in the metadata is worse
// than a failed step.
func newStepInfo(ref cache.ImmutableRef, resp map[string]string) (stepInfo, error) {
	si := stepInfo{
		config: resp[exptypes.ExporterImageConfigDigestKey],
	}
	// Extract command using the same description-prefix convention as
	// intermediateStepAnnotations in the OCI exporter.
	if cmd, ok := strings.CutPrefix(ref.GetDescription(), "mount / from exec "); ok {
		si.command = cmd
	}
	// Decode the full descriptor (digest, size, mediaType) from the base64
	// side-channel and strip the internal config.digest annotation.
	b64 := resp[exptypes.ExporterImageDescriptorKey]
	if b64 == "" {
		return stepInfo{}, errors.Errorf("docker exporter response is missing %q", exptypes.ExporterImageDescriptorKey)
	}
	dt, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return stepInfo{}, errors.Wrapf(err, "decoding %q", exptypes.ExporterImageDescriptorKey)
	}
	if err := json.Unmarshal(dt, &si.desc); err != nil {
		return stepInfo{}, errors.Wrapf(err, "unmarshaling %q", exptypes.ExporterImageDescriptorKey)
	}
	if si.desc.Digest == "" {
		return stepInfo{}, errors.Errorf("descriptor in %q has no digest", exptypes.ExporterImageDescriptorKey)
	}
	delete(si.desc.Annotations, exptypes.ExporterConfigDigestKey)
	return si, nil
}

// addIntermediateDescriptors builds an intermediate-image descriptor list from
// the Docker-stream path, converging on the same
// ExporterIntermediateImageDescriptorsKey format that the OCI batch path
// produces (index, command and config-digest annotations), and adds it to
// exporterResponse. It is a no-op when intermediate images are not enabled, or
// when no steps were captured (non-stream modes never populate steps).
func addIntermediateDescriptors(ctx context.Context, j *solver.Job, exporterResponse map[string]string) error {
	return j.EachValue(ctx, solver.KeyIntermediateImageAccumulator, func(v any) error {
		acc, ok := v.(*refAccumulator)
		if !ok {
			return nil
		}
		var descs []ocispecs.Descriptor
		for i, si := range acc.stepList() {
			if si.desc.Digest == "" {
				continue
			}
			desc := si.desc
			if desc.Annotations == nil {
				desc.Annotations = map[string]string{}
			}
			desc.Annotations[exptypes.ExporterIntermediateIndexKey] = strconv.Itoa(i)
			if si.command != "" {
				desc.Annotations[exptypes.ExporterIntermediateStepCommandKey] = si.command
			}
			if si.config != "" {
				desc.Annotations[exptypes.ExporterImageConfigDigestKey] = si.config
			}
			descs = append(descs, desc)
		}
		if len(descs) == 0 {
			return nil
		}
		dt, err := json.Marshal(descs)
		if err != nil {
			return errors.Wrap(err, "marshaling intermediate image descriptors")
		}
		exporterResponse[exptypes.ExporterIntermediateImageDescriptorsKey] = string(dt)
		return nil
	})
}

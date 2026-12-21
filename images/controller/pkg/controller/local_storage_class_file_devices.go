/*
Copyright 2026 Flant JSC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/sds-common-lib/conditions"
	"github.com/deckhouse/sds-common-lib/logger"
	slv "github.com/deckhouse/sds-local-volume/api/v1alpha1"
	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
)

// A class with spec.fileDevices keeps one file device and one thin pool, both
// named fileDevicesEntryName, on every node it selects.
const (
	fileDevicesEntryName  = "data"
	fileDevicesAllocation = "OnDemand"
	fileDevicesStrategy   = "PerNode"
	fileDevicesLVGType    = "Local"
	fileDevicesPoolSize   = "100%"
	// fileDevicesAllocationLimit is written out: the field of the template is
	// serialised even when empty, and an empty value is not the default.
	fileDevicesAllocationLimit = "150%"
	fileDevicesNamePrefix      = "lsc-"
	fileDevicesNameHexBits     = 10
)

// fileDevicesName is the name of the LVMVolumeGroupSet of a class with
// fileDevices and of the Volume Group it creates on each node: "lsc-" and the
// first ten hex digits of the SHA-256 of the class UID. Tied to the UID rather
// than to the name, so that a class deleted and created again under its name
// does not pick up the groups — and the Retain volumes — of the old one, and
// short enough for a Volume Group name and a label value.
func fileDevicesName(lsc *slv.LocalStorageClass) string {
	sum := sha256.Sum256([]byte(lsc.UID))
	return fileDevicesNamePrefix + hex.EncodeToString(sum[:])[:fileDevicesNameHexBits]
}

// fileDevicesNodeSelector is the class's nodeSelector narrowed to the nodes of
// the module: only there do the agent's file device and the CSI node meet. The
// module's label is a requirement of its own, added to the class's selector as
// it is: a class that asks for something else under the same key selects no
// node, rather than having its condition replaced.
func fileDevicesNodeSelector(lsc *slv.LocalStorageClass) *metav1.LabelSelector {
	sel := &metav1.LabelSelector{}
	if class := lsc.Spec.FileDevices.NodeSelector; class != nil {
		sel = class.DeepCopy()
	}
	sel.MatchExpressions = append(sel.MatchExpressions, metav1.LabelSelectorRequirement{
		Key: slv.CSINodeLabel, Operator: metav1.LabelSelectorOpIn, Values: []string{""},
	})
	return sel
}

// fileDevicesLabels mark the LVMVolumeGroupSet of the class and the groups it
// creates.
func fileDevicesLabels(lsc *slv.LocalStorageClass) map[string]string {
	return map[string]string{
		slv.LocalStorageClassUIDLabel: string(lsc.UID),
		slv.ManagedByLabel:            slv.ManagedByLocalStorageClass,
	}
}

// desiredFileDevicesSet is the LVMVolumeGroupSet a class with fileDevices keeps.
func desiredFileDevicesSet(lsc *slv.LocalStorageClass) *snc.LVMVolumeGroupSet {
	name := fileDevicesName(lsc)
	return &snc.LVMVolumeGroupSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Labels:      fileDevicesLabels(lsc),
			Annotations: map[string]string{slv.LocalStorageClassNameAnnotation: lsc.Name},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         slv.SchemeGroupVersion.String(),
				Kind:               "LocalStorageClass",
				Name:               lsc.Name,
				UID:                lsc.UID,
				Controller:         ptr.To(true),
				BlockOwnerDeletion: ptr.To(true),
			}},
		},
		Spec: snc.LVMVolumeGroupSetSpec{
			Strategy:     fileDevicesStrategy,
			NodeSelector: fileDevicesNodeSelector(lsc),
			LVGTemplate: snc.LVMVolumeGroupTemplate{
				Metadata:              snc.LVMVolumeGroupTemplateMeta{Labels: fileDevicesLabels(lsc)},
				Type:                  fileDevicesLVGType,
				ActualVGNameOnTheNode: name,
				FileDevices: []snc.LVMVolumeGroupFileDeviceSpec{{
					Name:       fileDevicesEntryName,
					SizeLimit:  lsc.Spec.FileDevices.SizeLimit,
					Allocation: fileDevicesAllocation,
				}},
				ThinPools: []snc.LVMVolumeGroupThinPoolSpec{{Name: fileDevicesEntryName, Size: fileDevicesPoolSize, AllocationLimit: fileDevicesAllocationLimit}},
			},
		},
	}
}

// ensureFileDevicesSet creates the LVMVolumeGroupSet of the class, or brings
// one that was edited by hand back to the class.
//
// The template's fileDevices directory is left to sds-node-configurator: its
// webhook fills it in on every LVMVolumeGroup, and the set carries it over from
// the groups, so the class does not compare it.
func ensureFileDevicesSet(ctx context.Context, cl client.Client, lsc *slv.LocalStorageClass) (*snc.LVMVolumeGroupSet, error) {
	desired := desiredFileDevicesSet(lsc)
	existing := &snc.LVMVolumeGroupSet{}
	err := cl.Get(ctx, client.ObjectKey{Name: desired.Name}, existing)
	switch {
	case apierrors.IsNotFound(err):
		if err := cl.Create(ctx, desired); err != nil {
			return nil, fmt.Errorf("create the LVMVolumeGroupSet %s: %w", desired.Name, err)
		}
		return desired, nil
	case err != nil:
		return nil, fmt.Errorf("get the LVMVolumeGroupSet %s: %w", desired.Name, err)
	}

	if uid := existing.Labels[slv.LocalStorageClassUIDLabel]; uid != string(lsc.UID) {
		return nil, fmt.Errorf("the LVMVolumeGroupSet %s exists and is not this class's (local-storage-class-uid %q)", existing.Name, uid)
	}
	if existing.DeletionTimestamp != nil {
		return nil, fmt.Errorf("the LVMVolumeGroupSet %s is being deleted", existing.Name)
	}

	// The directory a template entry leaves out is filled in on the groups,
	// not on the template, so it is compared as the class writes it.
	wantSpec := desired.Spec
	if len(existing.Spec.LVGTemplate.FileDevices) == 1 {
		wantSpec.LVGTemplate.FileDevices[0].Directory = existing.Spec.LVGTemplate.FileDevices[0].Directory
	}
	same := equality.Semantic.DeepEqual(existing.Spec, wantSpec) &&
		existing.Labels[slv.ManagedByLabel] == slv.ManagedByLocalStorageClass &&
		existing.Annotations[slv.LocalStorageClassNameAnnotation] == lsc.Name &&
		metav1.IsControlledBy(existing, lsc)
	if same {
		return existing, nil
	}

	updated := existing.DeepCopy()
	updated.Spec = wantSpec
	if updated.Labels == nil {
		updated.Labels = map[string]string{}
	}
	maps.Copy(updated.Labels, desired.Labels)
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	maps.Copy(updated.Annotations, desired.Annotations)
	if !metav1.IsControlledBy(updated, lsc) {
		updated.OwnerReferences = append(slices.DeleteFunc(slices.Clone(updated.OwnerReferences), func(r metav1.OwnerReference) bool {
			return r.Controller != nil && *r.Controller
		}), desired.OwnerReferences...)
	}
	if err := cl.Update(ctx, updated); err != nil {
		return nil, fmt.Errorf("update the LVMVolumeGroupSet %s: %w", updated.Name, err)
	}
	return updated, nil
}

// fileDevicesView is what a pass knows about the groups of a class with
// fileDevices.
type fileDevicesView struct {
	// effective are the groups new volumes of the class go to: Ready, of this
	// class, on a node the class selects and the CSI node runs on. Sorted.
	effective []slv.LocalStorageClassLVG
	// groups counts the class's groups on the nodes it selects, Ready or not.
	groups int
	// outsideSelector are the class's groups, as "<lvg> (<node>)", on nodes it
	// no longer selects: new volumes do not go there, existing ones go on.
	outsideSelector []string
	// outsideDataNodes are the nodes the class's nodeSelector matches that the
	// module does not run on.
	outsideDataNodes []string
}

// viewFileDevices works out the groups of the class from the LVMVolumeGroups and
// the nodes of the cluster.
func viewFileDevices(lsc *slv.LocalStorageClass, lvgList *snc.LVMVolumeGroupList, nodes []corev1.Node) (fileDevicesView, error) {
	var v fileDevicesView

	classSel := labels.Everything()
	if s := lsc.Spec.FileDevices.NodeSelector; s != nil {
		sel, err := metav1.LabelSelectorAsSelector(s)
		if err != nil {
			return v, fmt.Errorf("spec.fileDevices.nodeSelector: %w", err)
		}
		classSel = sel
	}
	selected := make(map[string]bool, len(nodes))
	for i := range nodes {
		n := &nodes[i]
		if !classSel.Matches(labels.Set(n.Labels)) {
			continue
		}
		if isCSINode(n) {
			selected[n.Name] = true
		} else if lsc.Spec.FileDevices.NodeSelector != nil {
			v.outsideDataNodes = append(v.outsideDataNodes, n.Name)
		}
	}

	for _, lvg := range lvgList.Items {
		if lvg.Labels[slv.LocalStorageClassUIDLabel] != string(lsc.UID) {
			continue
		}
		node := lvg.Spec.Local.NodeName
		if !selected[node] {
			v.outsideSelector = append(v.outsideSelector, fmt.Sprintf("%s (%s)", lvg.Name, node))
			continue
		}
		v.groups++
		if lvg.Status.Phase != snc.PhaseReady || lvg.DeletionTimestamp != nil {
			continue
		}
		v.effective = append(v.effective, slv.LocalStorageClassLVG{
			Name: lvg.Name,
			Thin: &slv.LocalStorageClassLVMThinPoolSpec{PoolName: fileDevicesEntryName},
		})
	}
	slices.SortFunc(v.effective, func(a, b slv.LocalStorageClassLVG) int { return strings.Compare(a.Name, b.Name) })
	slices.Sort(v.outsideSelector)
	slices.Sort(v.outsideDataNodes)
	return v, nil
}

// warning is the Ready=True detail of a class with fileDevices: the reason that
// matters most and a message naming everything.
func (v fileDevicesView) warning() (reason, message string) {
	var parts []string
	if len(v.outsideSelector) > 0 {
		reason = slv.ConditionReasonLVMVolumeGroupsOutsideSelector
		parts = append(parts, fmt.Sprintf("new volumes do not go to the LVMVolumeGroups %s: their nodes are no longer selected by spec.fileDevices.nodeSelector; the volumes on them go on working",
			strings.Join(v.outsideSelector, ", ")))
	}
	if len(v.outsideDataNodes) > 0 {
		if reason == "" {
			reason = slv.ConditionReasonNodesOutsideDataNodes
		}
		parts = append(parts, fmt.Sprintf("no storage is created on the nodes %s: they match spec.fileDevices.nodeSelector but do not run sds-local-volume; add them to spec.settings.dataNodes.nodeSelector of the module",
			strings.Join(v.outsideDataNodes, ", ")))
	}
	return reason, strings.Join(parts, "; ")
}

// publishFileDevicesStatus records the LVMVolumeGroupSet of the class and the
// groups new volumes go to. Written only when they change: the scheduler and
// the CSI driver read them on every volume.
func publishFileDevicesStatus(ctx context.Context, cl client.Client, lsc *slv.LocalStorageClass, setName string, effective []slv.LocalStorageClassLVG) error {
	if lsc.Status != nil && lsc.Status.LVMVolumeGroupSetName == setName &&
		equality.Semantic.DeepEqual(lsc.Status.LVMVolumeGroups, effective) {
		return nil
	}
	apply := func(o *slv.LocalStorageClass) {
		if o.Status == nil {
			o.Status = new(slv.LocalStorageClassStatus)
		}
		o.Status.LVMVolumeGroupSetName = setName
		o.Status.LVMVolumeGroups = slices.Clone(effective)
	}
	if err := conditions.UpdateStatus(ctx, cl, lsc, apply); err != nil {
		return fmt.Errorf("record the LVMVolumeGroups of the class: %w", err)
	}
	apply(lsc)
	return nil
}

// reconcileFileDevices keeps the LVMVolumeGroupSet of a class with fileDevices,
// publishes the groups new volumes go to, and returns what the rest of the pass
// needs: the effective groups (the StorageClass does not list them, but the
// capacity and the CSI node check work on them) and the view for the condition.
func reconcileFileDevices(ctx context.Context, cl client.Client, lsc *slv.LocalStorageClass, lvgList *snc.LVMVolumeGroupList) (fileDevicesView, error) {
	if err := ensureFinalizer(ctx, cl, lsc); err != nil {
		return fileDevicesView{}, err
	}
	set, err := ensureFileDevicesSet(ctx, cl, lsc)
	if err != nil {
		return fileDevicesView{}, err
	}
	nodes := &corev1.NodeList{}
	if err := cl.List(ctx, nodes); err != nil {
		return fileDevicesView{}, fmt.Errorf("list the nodes: %w", err)
	}
	view, err := viewFileDevices(lsc, lvgList, nodes.Items)
	if err != nil {
		return fileDevicesView{}, err
	}
	if err := publishFileDevicesStatus(ctx, cl, lsc, set.Name, view.effective); err != nil {
		return fileDevicesView{}, err
	}
	return view, nil
}

// setFileDevicesPending reports a class with fileDevices whose StorageClass is
// in place but none of whose groups is Ready yet: nothing can be placed on it.
// The groups' phase changes bring the next pass.
func setFileDevicesPending(ctx context.Context, cl client.Client, lsc *slv.LocalStorageClass, view fileDevicesView) error {
	msg := fmt.Sprintf("waiting for the LVMVolumeGroups of the class to become Ready (0 of %d)", view.groups)
	if view.groups == 0 {
		msg = "waiting for the LVMVolumeGroupSet of the class to create LVMVolumeGroups on the selected nodes"
	}
	return publishLocalStorageClassStatus(ctx, cl, lsc, metav1.Condition{
		Type:               slv.ConditionTypeReady,
		Status:             metav1.ConditionFalse,
		Reason:             conditions.ReasonPending,
		Message:            msg,
		ObservedGeneration: lsc.Generation,
	}, "", "")
}

// releaseFileDevices takes down what a class with fileDevices keeps, once its
// StorageClass is gone, and reports whether it is done.
//
// In two steps, each confirmed through reader, which goes past the cache:
//
//  1. The LVMVolumeGroupSet. Deleting it is a request; while it is still there
//     sds-node-configurator may go on reconciling it, and would create a group
//     again on a node right after this deleted it. So nothing else happens until
//     the set is gone.
//  2. The class's groups. A group with no volumes or snapshots left is deleted,
//     and the agent then removes its pool, its loop device and its file. A group
//     that still holds volumes — the data of Retain volumes — is let go of: the
//     class labels come off, annotations record which class it was, and from
//     then on it is an ordinary LVMVolumeGroup for the administrator.
//
// Done only when no group has carried the class label (apart from the ones
// being deleted) for releaseSettleTime: a set reconcile of sds-node-configurator
// that read the set before it went may still create a group a moment later, and
// the class has to be there to take it down. The start of that time is kept in
// an annotation of the class, so that a restart of the controller does not lose
// it; it starts over whenever a group turns up.
func releaseFileDevices(ctx context.Context, cl client.Client, reader client.Reader, log logger.Logger, lsc *slv.LocalStorageClass) (bool, error) {
	set := &snc.LVMVolumeGroupSet{}
	err := reader.Get(ctx, client.ObjectKey{Name: fileDevicesName(lsc)}, set)
	switch {
	case err == nil && set.Labels[slv.LocalStorageClassUIDLabel] == string(lsc.UID):
		if set.DeletionTimestamp == nil {
			if err := cl.Delete(ctx, set); client.IgnoreNotFound(err) != nil {
				return false, fmt.Errorf("delete the LVMVolumeGroupSet %s: %w", set.Name, err)
			}
			log.Info("deleted the LVMVolumeGroupSet, waiting for it to go", "lvmVolumeGroupSet", set.Name)
		}
		return false, nil
	case err != nil && !apierrors.IsNotFound(err):
		return false, fmt.Errorf("get the LVMVolumeGroupSet %s: %w", fileDevicesName(lsc), err)
	}

	lvgs, err := classGroups(ctx, reader, lsc)
	if err != nil {
		return false, err
	}
	if len(lvgs) > 0 {
		if err := markReleased(ctx, cl, lsc, false); err != nil {
			return false, err
		}
	}
	var errs []error
	for i := range lvgs {
		lvg := &lvgs[i]
		used, err := lvgHoldsVolumes(ctx, cl, lvg)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !used {
			if err := cl.Delete(ctx, lvg); client.IgnoreNotFound(err) != nil {
				errs = append(errs, fmt.Errorf("delete the LVMVolumeGroup %s: %w", lvg.Name, err))
				continue
			}
			log.Info("deleted the LVMVolumeGroup of the class", "lvmVolumeGroup", lvg.Name)
			continue
		}
		if err := letGoOfLVG(ctx, cl, lsc, lvg); err != nil {
			errs = append(errs, err)
			continue
		}
		log.Info("let go of the LVMVolumeGroup of the class: it still holds volumes", "lvmVolumeGroup", lvg.Name)
		if rec := eventRecorderFrom(ctx); rec != nil {
			rec.Eventf(lsc, lvg, corev1.EventTypeNormal, "LVMVolumeGroupReleased", "Release",
				"the LVMVolumeGroup %s still holds volumes and is kept as an ordinary LVMVolumeGroup", lvg.Name)
		}
	}
	if len(errs) > 0 {
		return false, errors.Join(errs...)
	}

	left, err := classGroups(ctx, reader, lsc)
	if err != nil {
		return false, err
	}
	if len(left) > 0 || len(lvgs) > 0 {
		return false, nil
	}
	since, err := time.Parse(time.RFC3339, lsc.Annotations[slv.FileDevicesReleasedAtAnnotation])
	if err != nil {
		return false, markReleased(ctx, cl, lsc, true)
	}
	return time.Since(since) >= releaseSettleTime, nil
}

// releaseSettleTime is how long the storage of a class being deleted has to
// stay gone before the class goes.
var releaseSettleTime = 30 * time.Second

// markReleased sets (on) or clears the FileDevicesReleasedAtAnnotation of lsc.
func markReleased(ctx context.Context, cl client.Client, lsc *slv.LocalStorageClass, on bool) error {
	_, has := lsc.Annotations[slv.FileDevicesReleasedAtAnnotation]
	if has == on && !on {
		return nil
	}
	patched := lsc.DeepCopy()
	if on {
		if patched.Annotations == nil {
			patched.Annotations = map[string]string{}
		}
		patched.Annotations[slv.FileDevicesReleasedAtAnnotation] = time.Now().UTC().Format(time.RFC3339)
	} else {
		delete(patched.Annotations, slv.FileDevicesReleasedAtAnnotation)
	}
	if err := cl.Patch(ctx, patched, client.MergeFrom(lsc)); err != nil {
		return fmt.Errorf("record the release of the file devices: %w", err)
	}
	lsc.Annotations = patched.Annotations
	lsc.ResourceVersion = patched.ResourceVersion
	return nil
}

// classGroups lists the groups that carry the class label and are not being
// deleted.
func classGroups(ctx context.Context, reader client.Reader, lsc *slv.LocalStorageClass) ([]snc.LVMVolumeGroup, error) {
	list := &snc.LVMVolumeGroupList{}
	if err := reader.List(ctx, list, client.MatchingLabels{slv.LocalStorageClassUIDLabel: string(lsc.UID)}); err != nil {
		return nil, fmt.Errorf("list the LVMVolumeGroups of the class: %w", err)
	}
	out := list.Items[:0]
	for _, lvg := range list.Items {
		if lvg.DeletionTimestamp == nil {
			out = append(out, lvg)
		}
	}
	return out, nil
}

// lvgHoldsVolumes reports whether lvg still holds logical volumes or snapshots,
// or its thin pool still has space allocated (a volume whose resource is gone).
func lvgHoldsVolumes(ctx context.Context, cl client.Client, lvg *snc.LVMVolumeGroup) (bool, error) {
	for _, tp := range lvg.Status.ThinPools {
		if tp.AllocatedSize.Sign() > 0 {
			return true, nil
		}
	}
	llvs := &snc.LVMLogicalVolumeList{}
	if err := cl.List(ctx, llvs); err != nil {
		return false, fmt.Errorf("list the LVMLogicalVolumes: %w", err)
	}
	for _, llv := range llvs.Items {
		if llv.Spec.LVMVolumeGroupName == lvg.Name {
			return true, nil
		}
	}
	snaps := &snc.LVMLogicalVolumeSnapshotList{}
	if err := cl.List(ctx, snaps); err != nil {
		if apimeta.IsNoMatchError(err) {
			return false, nil
		}
		return false, fmt.Errorf("list the LVMLogicalVolumeSnapshots: %w", err)
	}
	for _, s := range snaps.Items {
		if s.Status != nil && s.Status.NodeName == lvg.Spec.Local.NodeName && s.Status.ActualVGNameOnTheNode == lvg.Spec.ActualVGNameOnTheNode {
			return true, nil
		}
	}
	return false, nil
}

// letGoOfLVG removes the class labels from lvg and records whose it was.
func letGoOfLVG(ctx context.Context, cl client.Client, lsc *slv.LocalStorageClass, lvg *snc.LVMVolumeGroup) error {
	updated := lvg.DeepCopy()
	delete(updated.Labels, slv.LocalStorageClassUIDLabel)
	if updated.Labels[slv.ManagedByLabel] == slv.ManagedByLocalStorageClass {
		delete(updated.Labels, slv.ManagedByLabel)
	}
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	updated.Annotations[slv.LocalStorageClassNameAnnotation] = lsc.Name
	updated.Annotations[slv.LocalStorageClassUIDAnnotation] = string(lsc.UID)
	if err := cl.Update(ctx, updated); err != nil {
		return fmt.Errorf("let go of the LVMVolumeGroup %s: %w", lvg.Name, err)
	}
	return nil
}

// classLVGs returns the LVMVolumeGroups a class provisions on and whether they
// are thin: for a class with lvm the resolved spec, for a class with
// fileDevices the groups in its status, all thin. nil and false for neither.
func classLVGs(lsc *slv.LocalStorageClass, lvgList *snc.LVMVolumeGroupList) ([]slv.LocalStorageClassLVG, bool, error) {
	switch {
	case lsc.Spec.FileDevices != nil:
		if lsc.Status == nil {
			return nil, true, nil
		}
		return lsc.Status.LVMVolumeGroups, true, nil
	case lsc.Spec.LVM != nil:
		resolved, err := resolveEffectiveLVGs(lsc, lvgList)
		return resolved, lsc.Spec.LVM.Type == LVMThinType, err
	}
	return nil, false, nil
}

// dependentLVGNames returns the LVMVolumeGroups a class depends on for its
// volumes, out of lvgs, the groups of the cluster: the ones its spec names for a
// class with lvm (a labelSelector entry names none), and for a class with
// fileDevices every group that carries its UID — Ready or not, on a node it
// still selects or not, listed in its status or not: the volumes on a group the
// class no longer places new volumes on are still there.
func dependentLVGNames(lsc *slv.LocalStorageClass, lvgs []snc.LVMVolumeGroup) []string {
	var names []string
	switch {
	case lsc.Spec.FileDevices != nil:
		for _, lvg := range lvgs {
			if lvg.Labels[slv.LocalStorageClassUIDLabel] == string(lsc.UID) {
				names = append(names, lvg.Name)
			}
		}
		if lsc.Status != nil {
			for _, g := range lsc.Status.LVMVolumeGroups {
				if !slices.Contains(names, g.Name) {
					names = append(names, g.Name)
				}
			}
		}
	case lsc.Spec.LVM != nil:
		for _, e := range lsc.Spec.LVM.LVMVolumeGroups {
			if e.Name != "" {
				names = append(names, e.Name)
			}
		}
	}
	return names
}

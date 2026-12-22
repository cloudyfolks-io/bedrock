package release

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	sigyaml "sigs.k8s.io/yaml"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

const bedrockImagePrefix = "ghcr.io/cloudyfolks-io/bedrock:"

type ComponentConfig struct {
	Name        string   `json:"name"`
	Order       int      `json:"order"`
	Dirs        []string `json:"dirs,omitempty"`
	Chart       string   `json:"chart,omitempty"`
	Version     string   `json:"version,omitempty"`
	Namespace   string   `json:"namespace,omitempty"`
	Values      string   `json:"values,omitempty"`
	CRDsToGroup string   `json:"crdsToGroup,omitempty"`
	Image       string   `json:"image,omitempty"`
	ExtraImages []string `json:"extraImages,omitempty"`
	KeepTags    bool     `json:"keepTags,omitempty"`
	Addon       bool     `json:"addon,omitempty"`
	NoHooks     bool     `json:"noHooks,omitempty"`
	Omit        []string `json:"omit,omitempty"`
	// ApplyFirst lists kinds of the chart's objects that the group applies
	// before the chart's other objects, in this order. The applier applies
	// the objects of a group one by one in their order in the bundle.
	ApplyFirst []string `json:"applyFirst,omitempty"`
	// Versions makes an addon versioned, oldest first. Such an addon says
	// what it installs in the parts of its versions.
	Versions []AddonVersionConfig `json:"versions,omitempty"`
}

type AddonVersionConfig struct {
	Version string   `json:"version"`
	From    []string `json:"from,omitempty"`
	// A part is a component without order, addon and versions. Its name is
	// the Helm release name.
	Parts []ComponentConfig `json:"parts"`
}

type BuildConfig struct {
	K0sVersion  string            `json:"k0sVersion"`
	SupportedOS []string          `json:"supportedOS"`
	Components  []ComponentConfig `json:"components"`
}

type BuildOptions struct {
	Version    string
	Image      string
	Out        string
	Helm       string
	Root       string
	K0sBaseURL string
	CacheDir   string
	PinDigests bool
	Resolve    Resolver
	K0sVersion string
	Binaries   string
}

var releaseArches = []string{"amd64", "arm64"}

func LoadBuildConfig(path string) (BuildConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return BuildConfig{}, err
	}
	var cfg BuildConfig
	if err := sigyaml.UnmarshalStrict(raw, &cfg); err != nil {
		return BuildConfig{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := checkVersionsAreQuoted(raw); err != nil {
		return BuildConfig{}, fmt.Errorf("parse %s: %w", path, err)
	}
	seen := map[string]struct{}{}
	for _, component := range cfg.Components {
		if !validComponentName(component) {
			return BuildConfig{}, fmt.Errorf("component %q has an invalid name or order", component.Name)
		}
		if _, duplicate := seen[component.Name]; duplicate {
			return BuildConfig{}, fmt.Errorf("component %q is listed twice", component.Name)
		}
		if err := checkVersions(component); err != nil {
			return BuildConfig{}, fmt.Errorf("component %q: %w", component.Name, err)
		}
		seen[component.Name] = struct{}{}
	}
	return cfg, nil
}

// WithOptional adds the components of optional product files to a build
// configuration. An optional file lists add-ons only: it cannot change the
// core groups, the k0s version or the supported systems.
func WithOptional(cfg BuildConfig, paths ...string) (BuildConfig, error) {
	out := cfg
	out.Components = slices.Clone(cfg.Components)
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			return BuildConfig{}, err
		}
		var optional struct {
			Components []ComponentConfig `json:"components"`
		}
		if err := sigyaml.UnmarshalStrict(raw, &optional); err != nil {
			return BuildConfig{}, fmt.Errorf("parse %s: %w", path, err)
		}
		if len(optional.Components) == 0 {
			return BuildConfig{}, fmt.Errorf("%s lists no components", path)
		}
		for _, component := range optional.Components {
			if !component.Addon || !validComponentName(component) || component.CRDsToGroup != "" || len(component.Versions) > 0 {
				return BuildConfig{}, fmt.Errorf("%s: optional component %q must be an addon without versions that adds no CRDs to a core group", path, component.Name)
			}
			if slices.ContainsFunc(out.Components, func(known ComponentConfig) bool { return known.Name == component.Name }) {
				return BuildConfig{}, fmt.Errorf("%s: component %q is listed twice", path, component.Name)
			}
			out.Components = append(out.Components, component)
		}
	}
	return out, nil
}

func validComponentName(component ComponentConfig) bool {
	if component.Addon {
		return AddonNamePattern.MatchString(component.Name)
	}
	return GroupDirPattern.MatchString(fmt.Sprintf("%02d-%s", component.Order, component.Name))
}

var addonVersionPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

// checkVersionsAreQuoted refuses a version that YAML does not read as a
// string. It reads 1.20 as the number 1.2, and the decode into a string field
// keeps that without an error.
func checkVersionsAreQuoted(raw []byte) error {
	var written struct {
		Components []struct {
			Name     string `json:"name"`
			Versions []struct {
				Version any   `json:"version"`
				From    []any `json:"from"`
			} `json:"versions"`
		} `json:"components"`
	}
	if err := sigyaml.Unmarshal(raw, &written); err != nil {
		return err
	}
	for _, component := range written.Components {
		for _, version := range component.Versions {
			for _, line := range append(version.From, version.Version) {
				if _, ok := line.(string); !ok {
					return fmt.Errorf("component %q: write versions in quotes, YAML reads %v as something else than a string", component.Name, line)
				}
			}
		}
	}
	return nil
}

func checkVersions(component ComponentConfig) error {
	if len(component.Versions) == 0 {
		return nil
	}
	if !component.Addon {
		return fmt.Errorf("only an addon has versions")
	}
	if !reflect.DeepEqual(component, ComponentConfig{Name: component.Name, Addon: true, Versions: component.Versions}) {
		return fmt.Errorf("an addon with versions sets charts, dirs, images and the rest in its parts")
	}
	for i, version := range component.Versions {
		if !addonVersionPattern.MatchString(version.Version) {
			return fmt.Errorf("version %q is not a minor line such as 1.21", version.Version)
		}
		if i > 0 && compareVersions(component.Versions[i-1].Version, version.Version) >= 0 {
			return fmt.Errorf("versions must be ascending, %s is not newer than %s", version.Version, component.Versions[i-1].Version)
		}
		for _, from := range version.From {
			if !addonVersionPattern.MatchString(from) || compareVersions(from, version.Version) >= 0 {
				return fmt.Errorf("version %s: from %q is not an older version", version.Version, from)
			}
		}
		if err := checkParts(version, i == len(component.Versions)-1); err != nil {
			return fmt.Errorf("version %s: %w", version.Version, err)
		}
	}
	// A second version needs rules for the change from one to the other.
	if len(component.Versions) > 1 {
		return fmt.Errorf("an addon has one version until version changes have rules")
	}
	return nil
}

func checkParts(version AddonVersionConfig, newest bool) error {
	if len(version.Parts) == 0 {
		return fmt.Errorf("no parts")
	}
	seen := map[string]bool{}
	for _, part := range version.Parts {
		if !AddonNamePattern.MatchString(part.Name) || part.Order != 0 || part.Addon || len(part.Versions) > 0 {
			return fmt.Errorf("part %q needs a lower-case name and sets no order, addon or versions", part.Name)
		}
		if seen[part.Name] {
			return fmt.Errorf("part %q is listed twice", part.Name)
		}
		seen[part.Name] = true
		if part.CRDsToGroup != "" && !newest {
			return fmt.Errorf("part %q: only the newest version sets crdsToGroup", part.Name)
		}
	}
	return nil
}

func compareVersions(a, b string) int {
	line := func(version string) []int {
		major, minor, _ := strings.Cut(version, ".")
		x, _ := strconv.Atoi(major)
		y, _ := strconv.Atoi(minor)
		return []int{x, y}
	}
	return slices.Compare(line(a), line(b))
}

// unit is what Build renders into one manifest file: a component, or a part
// of an addon version.
type unit struct {
	ComponentConfig
	group    string
	file     string
	dropCRDs bool
}

func unitsOf(cfg BuildConfig) []unit {
	var units []unit
	for _, component := range cfg.Components {
		if len(component.Versions) == 0 {
			units = append(units, unit{ComponentConfig: component, group: groupDir(component), file: component.Name + ".yaml"})
			continue
		}
		for _, version := range component.Versions {
			units = append(units, partsOf(component, version)...)
		}
	}
	return units
}

func partsOf(component ComponentConfig, version AddonVersionConfig) []unit {
	newest := component.Versions[len(component.Versions)-1]
	units := make([]unit, 0, len(version.Parts))
	for i, part := range version.Parts {
		// The crds group holds the CRDs of the newest version. An older one
		// installs none of them again.
		drop := version.Version != newest.Version && slices.ContainsFunc(newest.Parts, func(other ComponentConfig) bool {
			return other.Name == part.Name && other.CRDsToGroup != ""
		})
		units = append(units, unit{ComponentConfig: part, group: path.Join(groupDir(component), version.Version), file: fmt.Sprintf("%02d-%s.yaml", i, part.Name), dropCRDs: drop})
	}
	return units
}

type rendered struct {
	group   string
	file    string
	objects []*unstructured.Unstructured
}

func groupDir(component ComponentConfig) string {
	if component.Addon {
		return addonsDir + "/" + component.Name
	}
	return fmt.Sprintf("%02d-%s", component.Order, component.Name)
}

func groupDirs(cfg BuildConfig) map[string]string {
	dirs := map[string]string{}
	for _, component := range cfg.Components {
		dirs[component.Name] = groupDir(component)
	}
	return dirs
}

func validateOut(out string) error {
	if out == "" {
		return fmt.Errorf("out must not be empty")
	}
	if filepath.Clean(out) == "/" {
		return fmt.Errorf("out %q is not a safe output directory", out)
	}
	abs, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	if abs == cwd {
		return fmt.Errorf("out %q is not a safe output directory", out)
	}
	return nil
}

func Build(cfg BuildConfig, opts BuildOptions) error {
	if err := validateOut(opts.Out); err != nil {
		return err
	}
	cfg = withOverrides(cfg, opts)
	dirs := groupDirs(cfg)
	var files []rendered
	for _, component := range unitsOf(cfg) {
		out, err := renderComponent(component, dirs, opts)
		if err != nil {
			return fmt.Errorf("component %s: %w", component.Name, err)
		}
		files = append(files, out...)
	}
	files = rewriteBedrockImage(files, opts.Image)
	var pins map[string]string
	if opts.PinDigests {
		resolve := opts.Resolve
		if resolve == nil {
			resolve = RemoteDigest
		}
		provisional := loadRenderedGroups(files)
		var err error
		pins, err = ResolveDigests(context.Background(), mergeImages(ImagesOf(provisional), extraImagesOf(cfg)), opts.Image, resolve)
		if err != nil {
			return err
		}
		files = PinImages(files, pins, keepTagFiles(cfg))
		cfg = pinExtraImages(cfg, pins)
	}
	if err := writeManifests(cfg, files, opts.Out); err != nil {
		return err
	}
	builtGroups, err := loadGroups(os.DirFS(opts.Out))
	if err != nil {
		return err
	}
	versioned := releaseAddons(cfg, files, pins, opts.Version)
	builtAddons, err := loadAddons(os.DirFS(opts.Out), versioned)
	if err != nil {
		return err
	}
	groups := append(builtGroups, addonGroups(builtAddons)...)
	// A keepTags group references its images by tag, but the release lists
	// them pinned: the bundle then pulls the resolved digest and names it by
	// both tag and digest, so the tag on the node is the pinned image.
	images := sortedImages(mergeImages(pinnedRefs(ImagesOf(groups), pins), extraImagesOf(cfg)))
	components := componentSpecs(cfg, builtGroups, builtAddons, opts.Version)
	for i := range components {
		components[i].Image = pinnedRefs([]string{components[i].Image}, pins)[0]
	}
	spec := platformv1.ReleaseSpec{
		Version:     opts.Version,
		Image:       opts.Image,
		K0sVersion:  cfg.K0sVersion,
		SupportedOS: cfg.SupportedOS,
		Components:  components,
		Addons:      versioned,
		Images:      images,
	}
	if opts.Binaries != "" {
		sums, err := binaryChecksums(opts.Binaries, opts.Version, releaseArches)
		if err != nil {
			return err
		}
		spec.BedrockChecksums = sums
	}
	if opts.K0sBaseURL != "" {
		sums, err := K0sChecksums(context.Background(), opts.K0sBaseURL, cfg.K0sVersion, releaseArches, opts.CacheDir)
		if err != nil {
			return err
		}
		spec.K0sChecksums = sums
		airgaps, err := K0sAirgapChecksums(context.Background(), opts.K0sBaseURL, cfg.K0sVersion, releaseArches)
		if err != nil {
			return err
		}
		spec.K0sAirgapChecksums = airgaps
	}
	return writeMetadata(opts.Out, spec, images)
}

func withOverrides(cfg BuildConfig, opts BuildOptions) BuildConfig {
	out := cfg
	if opts.K0sVersion != "" {
		out.K0sVersion = opts.K0sVersion
	}
	return out
}

func BinaryName(version, arch string) string {
	return fmt.Sprintf("bedrock-%s-linux-%s", version, arch)
}

func binaryChecksums(dir, version string, arches []string) (map[string]string, error) {
	sums := make(map[string]string, len(arches))
	for _, arch := range arches {
		sum, err := FileSHA256(filepath.Join(dir, BinaryName(version, arch)))
		if err != nil {
			return nil, fmt.Errorf("bedrock binary: %w", err)
		}
		sums[arch] = sum
	}
	return sums, nil
}

func sortedImages(images []string) []string {
	sorted := append([]string(nil), images...)
	sort.Strings(sorted)
	return sorted
}

func extraImagesOf(cfg BuildConfig) []string {
	var images []string
	for _, component := range unitsOf(cfg) {
		if component.Image != "" {
			images = append(images, component.Image)
		}
		images = append(images, component.ExtraImages...)
	}
	return images
}

func keepTagFiles(cfg BuildConfig) map[string]struct{} {
	files := map[string]struct{}{}
	for _, component := range unitsOf(cfg) {
		if component.KeepTags {
			files[path.Join(component.group, component.file)] = struct{}{}
		}
	}
	return files
}

func addonGroups(addons map[string]map[string][]*unstructured.Unstructured) []Group {
	var groups []Group
	for name, versions := range addons {
		for _, objects := range versions {
			groups = append(groups, Group{Name: name, Objects: objects})
		}
	}
	return groups
}

func loadRenderedGroups(files []rendered) []Group {
	byGroup := map[string][]*unstructured.Unstructured{}
	for _, file := range files {
		byGroup[file.group] = append(byGroup[file.group], file.objects...)
	}
	groups := make([]Group, 0, len(byGroup))
	for name, objects := range byGroup {
		groups = append(groups, Group{Name: name, Objects: objects})
	}
	return groups
}

func pinExtraImages(cfg BuildConfig, pins map[string]string) BuildConfig {
	cfg.Components = pinComponents(cfg.Components, pins)
	return cfg
}

func pinComponents(components []ComponentConfig, pins map[string]string) []ComponentConfig {
	out := make([]ComponentConfig, 0, len(components))
	for _, component := range components {
		extra := make([]string, 0, len(component.ExtraImages))
		for _, image := range component.ExtraImages {
			extra = append(extra, pinned(image, pins))
		}
		component.ExtraImages = extra
		component.Image = pinned(component.Image, pins)
		versions := slices.Clone(component.Versions)
		for i := range versions {
			versions[i].Parts = pinComponents(versions[i].Parts, pins)
		}
		component.Versions = versions
		out = append(out, component)
	}
	return out
}

func pinned(image string, pins map[string]string) string {
	if replacement, ok := pins[image]; ok {
		return replacement
	}
	return image
}

func pinnedRefs(images []string, pins map[string]string) []string {
	out := make([]string, 0, len(images))
	for _, image := range images {
		if pinned, found := pins[image]; found {
			image = pinned
		}
		out = append(out, image)
	}
	return out
}

func mergeImages(images, extra []string) []string {
	seen := map[string]struct{}{}
	merged := make([]string, 0, len(images)+len(extra))
	for _, image := range append(append([]string{}, images...), extra...) {
		if _, ok := seen[image]; ok {
			continue
		}
		seen[image] = struct{}{}
		merged = append(merged, image)
	}
	return merged
}

func renderComponent(u unit, dirs map[string]string, opts BuildOptions) ([]rendered, error) {
	component := u.ComponentConfig
	objects := namespaceFirst(component)
	for _, dir := range component.Dirs {
		loaded, err := loadObjects(os.DirFS(opts.Root), dir, component.Name)
		if err != nil {
			return nil, err
		}
		objects = append(objects, stripComponentLabel(loaded)...)
	}
	if component.Chart != "" {
		templated, err := helmTemplate(component, opts)
		if err != nil {
			return nil, err
		}
		templated = withoutOmitted(templated, component.Omit)
		templated = kindsFirst(templated, component.ApplyFirst)
		if component.Namespace != "" {
			templated, err = defaultNamespaces(templated, component.Namespace)
			if err != nil {
				return nil, err
			}
		}
		objects = append(objects, templated...)
	}
	if u.dropCRDs {
		_, objects = partitionCRDs(objects)
	}
	return placeCRDs(u, dirs, objects)
}

func withoutOmitted(objects []*unstructured.Unstructured, omit []string) []*unstructured.Unstructured {
	return slices.DeleteFunc(slices.Clone(objects), func(obj *unstructured.Unstructured) bool {
		return slices.Contains(omit, obj.GetKind()+"/"+obj.GetName())
	})
}

func kindsFirst(objects []*unstructured.Unstructured, kinds []string) []*unstructured.Unstructured {
	if len(kinds) == 0 {
		return objects
	}
	rank := func(obj *unstructured.Unstructured) int {
		if i := slices.Index(kinds, obj.GetKind()); i >= 0 {
			return i
		}
		return len(kinds)
	}
	sorted := slices.Clone(objects)
	slices.SortStableFunc(sorted, func(a, b *unstructured.Unstructured) int { return rank(a) - rank(b) })
	return sorted
}

func namespaceFirst(component ComponentConfig) []*unstructured.Unstructured {
	if component.Chart == "" || component.Namespace == "" || component.Namespace == "kube-system" {
		return nil
	}
	return []*unstructured.Unstructured{namespaceObject(component.Namespace)}
}

func placeCRDs(component unit, dirs map[string]string, objects []*unstructured.Unstructured) ([]rendered, error) {
	group, file := component.group, component.file
	if component.CRDsToGroup == "" {
		return []rendered{{group: group, file: file, objects: objects}}, nil
	}
	target, ok := dirs[component.CRDsToGroup]
	if !ok {
		return nil, fmt.Errorf("crdsToGroup %q is not a component", component.CRDsToGroup)
	}
	crds, rest := partitionCRDs(objects)
	out := []rendered{{group: group, file: file, objects: rest}}
	if len(crds) > 0 {
		out = append([]rendered{{group: target, file: component.Name + "-crds.yaml", objects: crds}}, out...)
	}
	return out, nil
}

func helmTemplate(component ComponentConfig, opts BuildOptions) ([]*unstructured.Unstructured, error) {
	args := []string{"template", component.Name, filepath.Join(opts.Root, component.Chart), "--include-crds"}
	if component.Namespace != "" {
		args = append(args, "--namespace", component.Namespace)
	}
	if component.Values != "" {
		args = append(args, "-f", filepath.Join(opts.Root, component.Values))
	}
	if component.NoHooks {
		args = append(args, "--no-hooks")
	}
	cmd := exec.Command(opts.Helm, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("helm template: %w: %s", err, stderr.String())
	}
	return splitDocuments(stdout.Bytes())
}

func partitionCRDs(objects []*unstructured.Unstructured) ([]*unstructured.Unstructured, []*unstructured.Unstructured) {
	var crds, rest []*unstructured.Unstructured
	for _, obj := range objects {
		if obj.GetKind() == "CustomResourceDefinition" {
			crds = append(crds, obj)
			continue
		}
		rest = append(rest, obj)
	}
	return crds, rest
}

func namespaceObject(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": name}}}
}

func stripComponentLabel(objects []*unstructured.Unstructured) []*unstructured.Unstructured {
	out := make([]*unstructured.Unstructured, 0, len(objects))
	for _, obj := range objects {
		copy := obj.DeepCopy()
		labels := copy.GetLabels()
		delete(labels, ComponentLabel)
		if len(labels) == 0 {
			labels = nil
		}
		copy.SetLabels(labels)
		out = append(out, copy)
	}
	return out
}

func rewriteBedrockImage(files []rendered, image string) []rendered {
	return rewriteImageRefs(files, func(current string) (string, bool) {
		if strings.HasPrefix(current, bedrockImagePrefix) {
			return image, true
		}
		return "", false
	})
}

func rewriteImageRefs(files []rendered, decide func(current string) (string, bool)) []rendered {
	out := make([]rendered, 0, len(files))
	for _, file := range files {
		out = append(out, rendered{group: file.group, file: file.file, objects: rewriteObjectImages(file.objects, decide)})
	}
	return out
}

func rewriteObjectImages(objects []*unstructured.Unstructured, decide func(current string) (string, bool)) []*unstructured.Unstructured {
	out := make([]*unstructured.Unstructured, 0, len(objects))
	for _, obj := range objects {
		copy := obj.DeepCopy()
		walkImageFields(copy.Object, decide)
		out = append(out, copy)
	}
	return out
}

func walkImageFields(node any, decide func(current string) (string, bool)) {
	switch value := node.(type) {
	case map[string]any:
		for key, child := range value {
			if key == "image" {
				if current, ok := child.(string); ok {
					if replacement, found := decide(current); found {
						value[key] = replacement
					}
					continue
				}
			}
			walkImageFields(child, decide)
		}
	case []any:
		for _, child := range value {
			walkImageFields(child, decide)
		}
	}
}

func writeManifests(cfg BuildConfig, files []rendered, out string) error {
	if err := os.RemoveAll(filepath.Join(out, manifestsDir)); err != nil {
		return err
	}
	for _, component := range unitsOf(cfg) {
		if err := os.MkdirAll(filepath.Join(out, manifestsDir, component.group), 0o755); err != nil {
			return err
		}
	}
	for _, file := range mergeRendered(files) {
		if len(file.objects) == 0 {
			continue
		}
		var buf bytes.Buffer
		for _, obj := range file.objects {
			raw, err := sigyaml.Marshal(obj.Object)
			if err != nil {
				return err
			}
			buf.WriteString("---\n")
			buf.Write(raw)
		}
		if err := os.WriteFile(filepath.Join(out, manifestsDir, file.group, file.file), buf.Bytes(), 0o644); err != nil {
			return err
		}
	}
	return nil
}

type renderedKey struct {
	group string
	file  string
}

func mergeRendered(files []rendered) []rendered {
	order := make([]renderedKey, 0, len(files))
	objectsByKey := map[renderedKey][]*unstructured.Unstructured{}
	for _, file := range files {
		key := renderedKey{group: file.group, file: file.file}
		if _, seen := objectsByKey[key]; !seen {
			order = append(order, key)
		}
		objectsByKey[key] = append(objectsByKey[key], file.objects...)
	}
	merged := make([]rendered, 0, len(order))
	for _, key := range order {
		merged = append(merged, rendered{group: key.group, file: key.file, objects: objectsByKey[key]})
	}
	return merged
}

func componentSpecs(cfg BuildConfig, groups []Group, addons map[string]map[string][]*unstructured.Unstructured, version string) []platformv1.ReleaseComponent {
	byName := map[string]Group{}
	for _, group := range groups {
		byName[group.Name] = group
	}
	specs := make([]platformv1.ReleaseComponent, 0, len(cfg.Components))
	for _, component := range cfg.Components {
		objects := byName[component.Name].Objects
		if component.Addon {
			objects = addons[component.Name][""]
		}
		// A versioned addon shows as the component of its newest version.
		if len(component.Versions) > 0 {
			newest := component.Versions[len(component.Versions)-1]
			component = mergedParts(component.Name, newest.Parts)
			objects = addons[component.Name][newest.Version]
		}
		specs = append(specs, componentSpec(component, ImagesOf([]Group{{Objects: objects}}), version))
	}
	return specs
}

func mergedParts(name string, parts []ComponentConfig) ComponentConfig {
	merged := ComponentConfig{Name: name, Version: parts[0].Version}
	for _, part := range parts {
		if merged.Image == "" {
			merged.Image = part.Image
		}
		merged.ExtraImages = append(merged.ExtraImages, part.ExtraImages...)
	}
	return merged
}

func componentSpec(component ComponentConfig, rendered []string, version string) platformv1.ReleaseComponent {
	if component.Version != "" {
		version = component.Version
	}
	return platformv1.ReleaseComponent{Name: component.Name, Version: version, Image: primaryImage(component, rendered)}
}

func releaseAddons(cfg BuildConfig, files []rendered, pins map[string]string, version string) []platformv1.ReleaseAddon {
	objects := map[string][]*unstructured.Unstructured{}
	for _, file := range files {
		key := path.Join(file.group, file.file)
		objects[key] = append(objects[key], file.objects...)
	}
	var addons []platformv1.ReleaseAddon
	for _, component := range cfg.Components {
		if len(component.Versions) == 0 {
			continue
		}
		addon := platformv1.ReleaseAddon{Name: component.Name}
		for _, entry := range component.Versions {
			listed := platformv1.ReleaseAddonVersion{Version: entry.Version, From: entry.From}
			for _, part := range partsOf(component, entry) {
				images := ImagesOf([]Group{{Objects: objects[path.Join(part.group, part.file)]}})
				spec := componentSpec(part.ComponentConfig, images, version)
				spec.Image = pinned(spec.Image, pins)
				listed.Parts = append(listed.Parts, spec)
			}
			addon.Versions = append(addon.Versions, listed)
		}
		addons = append(addons, addon)
	}
	return addons
}

func primaryImage(component ComponentConfig, rendered []string) string {
	switch {
	case component.Image != "":
		return component.Image
	case len(rendered) > 0:
		return rendered[0]
	case len(component.ExtraImages) > 0:
		return component.ExtraImages[0]
	}
	return ""
}

func writeMetadata(out string, spec platformv1.ReleaseSpec, images []string) error {
	raw, err := sigyaml.Marshal(spec)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, releaseFile), raw, 0o644); err != nil {
		return err
	}
	sorted := append([]string(nil), images...)
	sort.Strings(sorted)
	return os.WriteFile(filepath.Join(out, imagesFile), []byte(strings.Join(sorted, "\n")+"\n"), 0o644)
}

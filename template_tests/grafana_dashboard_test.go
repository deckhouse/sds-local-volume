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

package templatetests

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	"helm.sh/helm/v3/pkg/releaseutil"
	"sigs.k8s.io/yaml"
)

type dashboardPanel struct {
	Type    string `json:"type"`
	Title   string `json:"title"`
	GridPos struct {
		H, W, X, Y int
	} `json:"gridPos"`
	Targets []struct {
		RefID   string `json:"refId"`
		Expr    string `json:"expr"`
		Instant bool   `json:"instant"`
	} `json:"targets"`
}

type dashboard struct {
	UID        string           `json:"uid"`
	Panels     []dashboardPanel `json:"panels"`
	Templating struct {
		List []struct {
			Name string `json:"name"`
		} `json:"list"`
	} `json:"templating"`
}

func TestGrafanaDashboardIsRendered(t *testing.T) {
	definitions := renderDashboards(t, "prometheus")
	if len(definitions) != 1 {
		t.Fatalf("got %d GrafanaDashboardDefinitions, want 1", len(definitions))
	}
	var d dashboard
	if err := json.Unmarshal([]byte(definitions[0]), &d); err != nil {
		t.Fatalf("the definition is not valid JSON: %v", err)
	}
	if d.UID != "sds-local-volume" {
		t.Errorf("uid is %q: links to the dashboard depend on it", d.UID)
	}

	variables := []string{"__rate_interval"}
	for _, v := range d.Templating.List {
		variables = append(variables, v.Name)
	}
	variable := regexp.MustCompile(`\$\{?([a-zA-Z_]\w*)`)
	var row string
	for i, p := range d.Panels {
		if p.Type == "row" {
			row = p.Title
		}
		// A range query with lastNotNull keeps showing the last healthy value
		// after the metric is gone.
		if row == "Health" && p.Type == "stat" && !p.Targets[0].Instant {
			t.Errorf("panel %q must read the current value with an instant query", p.Title)
		}
		if g := p.GridPos; g.W < 1 || g.H < 1 || g.X < 0 || g.X+g.W > 24 {
			t.Errorf("panel %q does not fit the 24-column grid: %+v", p.Title, g)
		}
		for _, o := range d.Panels[i+1:] {
			a, b := p.GridPos, o.GridPos
			if a.X < b.X+b.W && b.X < a.X+a.W && a.Y < b.Y+b.H && b.Y < a.Y+a.H {
				t.Errorf("panels %q and %q overlap", p.Title, o.Title)
			}
		}
		if p.Type != "row" && len(p.Targets) == 0 {
			t.Errorf("panel %q has no query", p.Title)
		}
		for _, target := range p.Targets {
			for _, m := range variable.FindAllStringSubmatch(target.Expr, -1) {
				if !slices.Contains(variables, m[1]) {
					t.Errorf("query %s of panel %q uses the undefined variable %q", target.RefID, p.Title, m[1])
				}
			}
		}
	}
}

func TestGrafanaDashboardNeedsPrometheusModule(t *testing.T) {
	if n := len(renderDashboards(t)); n != 0 {
		t.Errorf("got %d GrafanaDashboardDefinitions without the prometheus module, want none", n)
	}
}

func renderDashboards(t *testing.T, enabledModules ...any) []string {
	t.Helper()
	c, err := loader.LoadDir("..")
	if err != nil {
		t.Fatal(err)
	}
	const file = "templates/monitoring.yaml"
	c.Templates = slices.DeleteFunc(c.Templates, func(f *chart.File) bool {
		return f.Name != file && !strings.HasPrefix(f.Name, "templates/_")
	})
	values, err := chartutil.ReadValuesFile("testdata/full-values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	global, err := values.Table("global")
	if err != nil {
		t.Fatal(err)
	}
	global["enabledModules"] = enabledModules
	renderValues, err := chartutil.ToRenderValues(c, values, chartutil.ReleaseOptions{
		Name: c.Name(), Namespace: "d8-sds-local-volume", IsInstall: true,
	}, chartutil.DefaultCapabilities)
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := engine.Render(c, renderValues)
	if err != nil {
		t.Fatal(err)
	}
	var definitions []string
	for _, manifest := range releaseutil.SplitManifests(rendered[c.Name()+"/"+file]) {
		var object struct {
			Kind string `json:"kind"`
			Spec struct {
				Definition string `json:"definition"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal([]byte(manifest), &object); err != nil {
			t.Fatal(err)
		}
		if object.Kind == "GrafanaDashboardDefinition" {
			definitions = append(definitions, object.Spec.Definition)
		}
	}
	return definitions
}

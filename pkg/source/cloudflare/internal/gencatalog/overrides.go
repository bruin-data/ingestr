package main

import "strings"

type keyOverride struct {
	pk          []string
	incremental string
}

// keyOverrides pins primary/incremental keys where the schema heuristics pick the wrong field.
var keyOverrides = map[string]keyOverride{
	"/zones/{zone_id}/logs/received": {pk: []string{"RayID"}, incremental: "EdgeStartTimestamp"},
}

type parentOverride struct {
	parent string
	field  string
}

// prefixParentOverrides wire a param for every path under a prefix, keyed "prefix#param".
var prefixParentOverrides = map[string]parentOverride{
	"/accounts/{account_id}/basin-catalog/#bucket_name":                {parent: "/accounts/{account_id}/r2/buckets", field: "name"},
	"/accounts/{account_id}/event_notifications/r2/#bucket_name":       {parent: "/accounts/{account_id}/r2/buckets", field: "name"},
	"/accounts/{account_id}/builds/workers/{script_name}/#script_name": {parent: "/accounts/{account_id}/workers/scripts", field: "id"},
}

func lookupParentOverride(path, param string) (parentOverride, bool) {
	if o, ok := parentOverrides[path+"#"+param]; ok {
		return o, true
	}
	for key, o := range prefixParentOverrides {
		prefix, name, _ := strings.Cut(key, "#")
		if name == param && strings.HasPrefix(path, prefix) {
			return o, true
		}
	}
	return parentOverride{}, false
}

// parentOverrides wires path params whose parent list the heuristics can't find, keyed "path#param".
var parentOverrides = map[string]parentOverride{
	"/accounts/{account_id}/storage/kv/namespaces/{namespace_id}/values/{key_name}#key_name":   {parent: "/accounts/{account_id}/storage/kv/namespaces/{namespace_id}/keys", field: "name"},
	"/accounts/{account_id}/storage/kv/namespaces/{namespace_id}/metadata/{key_name}#key_name": {parent: "/accounts/{account_id}/storage/kv/namespaces/{namespace_id}/keys", field: "name"},
	"/accounts/{account_id}/triggers/{script_name}#script_name":                                {parent: "/accounts/{account_id}/workers/scripts", field: "id"},
	"/accounts/{account_id}/settings/transformations/workers/{script_name}#script_name":        {parent: "/accounts/{account_id}/workers/scripts", field: "id"},
	"/accounts/{account_id}/builds/workers/{script_name}/deploy_hooks#script_name":             {parent: "/accounts/{account_id}/workers/scripts", field: "id"},
	"/accounts/{account_id}/builds/workers/{script_tag}#script_tag":                            {parent: "/accounts/{account_id}/workers/scripts", field: "tag"},
	"/accounts/{account_id}/builds/workers/{script_tag}/previews#script_tag":                   {parent: "/accounts/{account_id}/workers/scripts", field: "tag"},
	"/accounts/{account_id}/builds/workers/{external_script_id}/builds#external_script_id":     {parent: "/accounts/{account_id}/workers/scripts", field: "tag"},
	"/accounts/{account_id}/builds/workers/{external_script_id}/triggers#external_script_id":   {parent: "/accounts/{account_id}/workers/scripts", field: "tag"},
}

// skipPath drops GET routes that change state (DevTools target activate/close) or are
// internal health/test probes rather than data.
func skipPath(p string) bool {
	switch p {
	case "/live", "/ready", "/signed-url":
		return true
	}
	return strings.Contains(p, "/json/activate/") || strings.Contains(p, "/json/close/")
}

func applyOverrides(ep *Endpoint) {
	switch ep.Path {
	case "/zones/{zone_id}/logs/received":
		// Logpull streams NDJSON; the spec declares it as JSON.
		ep.Format = "ndjson"
		ep.List = true
		ep.ResultPath = ""
		ep.Paging = nil
		ep.Time = &TimeFilter{Start: "start", End: "end", Format: "rfc3339", Required: true}
		ep.Required = nil
	case "/zones/{zone_id}/logs/rayids/{ray_id}":
		ep.Format = "ndjson"
		ep.List = true
		ep.ResultPath = ""
	}
}

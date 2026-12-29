package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"tgagent/internal/codeindex"
	"tgagent/internal/core"
)

func codeLookupSpecs() []Spec {
	return []Spec{
		{Name: "code_lookup", Category: CatHost, ReadOnly: true, ConcurrentSafe: true,
			Desc:   "Look up where a feature, HTTP API route, admin page/menu, frontend view, Go handler or DB table lives in the code repository, using a prebuilt code index (milliseconds). Accepts Traditional/Simplified Chinese or English (e.g. 「電投手的帳密要在哪裡開設跟管理」, betting_operator, 限紅). Returns grouped file:line results. Use this BEFORE bash grep when locating code.",
			Schema: objSchema(`"query":` + strProp("feature, page, API, table or question to locate") + `,"scope":` + strProp("optional: routes, ui, tables, symbols (comma separated)")),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				q := strings.TrimSpace(argStr(args, "query"))
				if q == "" {
					return "", fmt.Errorf("query is required")
				}
				root := d.Workspace
				if root == "" {
					root = "."
				}
				idx, _, err := codeindex.Get(root)
				if err != nil {
					return "", fmt.Errorf("code index unavailable: %w", err)
				}
				return idx.Query(q, argStr(args, "scope")), nil
			}},
	}
}

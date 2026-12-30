package tools

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

var (
	missingRelationRe = regexp.MustCompile(`relation "([^"]+)" does not exist`)
	missingColumnRe   = regexp.MustCompile(`column "?([A-Za-z0-9_.]+)"? does not exist`)
	fromTableRe       = regexp.MustCompile(`(?i)\b(?:from|join|update|into)\s+([A-Za-z_][A-Za-z0-9_.]*)`)
	sqlIdentRe        = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// schemaHintForSQLError appends the real schema to a failed SQL query result:
// the table list when a table does not exist, or the columns of the tables
// used when a column does not exist. Only read-only catalog queries are run,
// through the same command prefix (e.g. docker exec ... psql) as the original.
func schemaHintForSQLError(ctx context.Context, cmd, text string) string {
	if !strings.Contains(cmd, "psql") {
		return ""
	}
	rel := missingRelationRe.FindStringSubmatch(text)
	col := missingColumnRe.FindStringSubmatch(text)
	if rel == nil && col == nil {
		return ""
	}
	idx := strings.Index(cmd, "psql")
	prefix := cmd[:idx]
	if strings.ContainsAny(prefix, ";|&") {
		return ""
	}
	run := func(sql string) string {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		full := prefix + "psql \"$PG_RO_DSN\" -Atc \"" + sql + "\""
		if !strings.Contains(cmd, "$PG_RO_DSN") {
			return ""
		}
		c := exec.CommandContext(cctx, "bash", "-lc", full)
		killProcessGroupOnCancel(c)
		out, _ := c.CombinedOutput()
		return strings.TrimSpace(string(out))
	}
	var sb strings.Builder
	if rel != nil {
		if tables := run("SELECT table_name FROM information_schema.tables WHERE table_schema='public' ORDER BY table_name"); tables != "" {
			sb.WriteString("\n\n[schema hint] 資料表 " + rel[1] + " 不存在。目前 public schema 的資料表：\n")
			sb.WriteString(strings.ReplaceAll(tables, "\n", ", "))
		}
	}
	if col != nil {
		seen := map[string]bool{}
		for _, m := range fromTableRe.FindAllStringSubmatch(cmd, -1) {
			name := m[1]
			if i := strings.LastIndex(name, "."); i >= 0 {
				name = name[i+1:]
			}
			if !sqlIdentRe.MatchString(name) || seen[name] || name == "information_schema" {
				continue
			}
			seen[name] = true
			if cols := run(fmt.Sprintf("SELECT column_name FROM information_schema.columns WHERE table_name='%s' ORDER BY ordinal_position", name)); cols != "" {
				sb.WriteString("\n\n[schema hint] " + name + " 的欄位：" + strings.ReplaceAll(cols, "\n", ", "))
			}
		}
		if len(seen) == 0 {
			if tables := run("SELECT table_name FROM information_schema.tables WHERE table_schema='public' ORDER BY table_name"); tables != "" {
				sb.WriteString("\n\n[schema hint] 目前 public schema 的資料表：" + strings.ReplaceAll(tables, "\n", ", "))
			}
		}
	}
	if sb.Len() > 0 {
		sb.WriteString("\n請先依上面的實際結構改寫查詢，不要再猜資料表或欄位名稱。")
	}
	return sb.String()
}

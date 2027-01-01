package repository

import (
	"context"
	"fmt"
	"strings"

	"github.com/jmoiron/sqlx"
)

// CatalogOptions 指定分组身份和成员页。默认管理端合并跨仓同坐标及同仓无坐标文件。
// 门户按来源分开，Raw 每个路径作为一个独立结果，便于逐个浏览、定位和下载。
type CatalogOptions struct {
	BySource      bool
	HideSnapshots bool
	Kind          string
	Coordinate    string
	Version       string
	Sources       []string
	MemberPage    int
}

const MemberPageSize = 100

type PackageHead struct {
	Kind       string
	Coordinate string
	Owner      int64
	Files      int
	Versions   int
	Latest     string
	Score      []byte
	Packages   int
	Total      int
	Members    []Asset `db:"-"`
}
type CatalogPage struct {
	Items        []Asset
	Facets       []SearchFacet
	Total        int
	PackageTotal int
	Heads        []PackageHead
}

// index 已就绪时由组合索引直接定位坐标。迁移回填期间未覆盖的历史行使用相同的纯函数投影。
// 两种读法都在调用者的同一快照内完成，WHERE 中的 id / repository_id / path 唯一指向 asset。
type catalogPlan struct {
	from, kind, coordinate, version, owner string
	ready                                  bool
}

func newCatalogPlan(ready, bySource bool) catalogPlan {
	join := " JOIN "
	if !ready {
		join = " LEFT JOIN "
	}
	expr := func(field string) string {
		if ready {
			return "p." + field
		}
		return "coalesce(p." + field + ",catalog_field(fmt,path,'" + field + "'))"
	}
	plan := catalogPlan{from: "asset" + join + "asset_package p ON p.asset_id=id JOIN (SELECT id AS rid, name AS rname, format AS fmt FROM repository) r ON rid=repository_id", kind: expr("kind"), version: expr("version"), coordinate: expr("coordinate"), owner: "CAST(0 AS INTEGER)", ready: ready}
	if bySource {
		plan.owner = "repository_id"
		if ready {
			plan.owner = "p.repo_id"
		}
	} else {
		plan.coordinate = "CASE WHEN " + plan.kind + "='file' THEN rname ELSE " + plan.coordinate + " END"
	}
	return plan
}

func (p catalogPlan) filters(f SearchFilter, ids []int64, o CatalogOptions) (string, []any) {
	where, args := buildSearchWhereIndexed(f, ids)
	if o.HideSnapshots {
		where += " AND " + p.version + " NOT LIKE '%-SNAPSHOT'"
	}
	for _, entry := range []struct{ col, value string }{{p.kind, o.Kind}, {p.coordinate, o.Coordinate}, {p.version, o.Version}} {
		if entry.value != "" {
			where += " AND " + entry.col + "=?"
			args = append(args, entry.value)
		}
	}
	return where, args
}

// 让坐标查找从结构化键开始，全文检索从 rowid 命中集开始。
// 否则 SQLite 可能优先按 repository_id 遍历整仓，即使只命中一个文件。
func (p catalogPlan) source(q SearchAggregateQuery, o CatalogOptions) string {
	if !p.ready || !o.BySource || q.Sort == "repo" {
		return p.from
	}
	if o.Kind != "" && o.Coordinate != "" {
		return "asset_package p INDEXED BY asset_package_key CROSS JOIN asset ON id=p.asset_id"
	}
	if q.Filter.UseFullTextIndex && len(indexableTerms(q.Filter.IncludeTerms)) > 0 {
		return "asset NOT INDEXED CROSS JOIN asset_package p ON p.asset_id=id"
	}
	return "asset_package p INDEXED BY asset_package_key CROSS JOIN asset ON id=p.asset_id"
}

// 包排序在分页前完成，最后的完整身份键防止时间并列时重复或跳项。
func packageOrder(q SearchAggregateQuery) string {
	dir := " ASC"
	if q.Order == "desc" {
		dir = " DESC"
	}
	order := "score DESC, latest DESC"
	switch q.Sort {
	case "updated":
		order = "latest" + dir
	case "name":
		order = "coordinate" + dir
	case "repo":
		order = "first_repo" + dir
	case "path":
		order = "first_path" + dir
	case "size":
		order = "bytes" + dir
	}
	return order + ", coordinate ASC, kind ASC, owner ASC"
}

// 仅门户的单词查询使用该层级。版本精度仍是第一排序键，跨仓合并的旧接口保持原排序。
// 参数在 CTE 内绑定，包含 SQL 通配符的文件名也按字面值比较。
func (p catalogPlan) portalRank() string {
	name := "CASE WHEN " + p.kind + "='maven' THEN substr(" + p.coordinate + ",instr(" + p.coordinate + ",':')+1) WHEN " + p.kind + "='npm' THEN substr(" + p.coordinate + ",instr(" + p.coordinate + ",'/')+1) ELSE '' END"
	return `,MAX(CASE
 WHEN lower(` + p.version + `)=term THEN 5
 WHEN lower(` + name + `)=term OR (` + p.kind + `!='file' AND lower(` + p.coordinate + `)=term) THEN 4
 WHEN lower(path)=term OR substr(lower(path),-length(term)-1)='/'||term THEN 3
 WHEN instr(lower(` + name + `),term)=1 OR instr(lower(path),term)=1 THEN 2
 ELSE 1 END) AS match_rank`
}

func (p catalogPlan) heads(ctx context.Context, tx *sqlx.Tx, q SearchAggregateQuery, o CatalogOptions) ([]PackageHead, error) {
	where, args := p.filters(q.Filter, q.RepoIDs, o)
	score := "X'00'"
	if q.Sort == "" && len(q.Filter.IncludeTerms) > 0 {
		// 只对版本确实包含搜索词的行计算数字向量，避免普通包名查询逐行进入 Go。
		tests := make([]string, 0, len(q.Filter.IncludeTerms))
		prefix := make([]any, 0, len(q.Filter.IncludeTerms)+1)
		for _, term := range q.Filter.IncludeTerms {
			tests = append(tests, "instr(lower("+p.version+"),lower(?))>0")
			prefix = append(prefix, term)
		}
		score = "MAX(CASE WHEN " + strings.Join(tests, " OR ") + " THEN catalog_score(" + p.version + ",?) ELSE X'00' END)"
		args = append(append(prefix, strings.Join(q.Filter.IncludeTerms, "\x00")), args...)
	}
	extra := ""
	switch q.Sort {
	case "repo":
		extra = ",min(rname) AS first_repo"
	case "path":
		extra = ",min(path) AS first_path"
	case "size":
		extra = ",sum(size) AS bytes"
	}
	order := packageOrder(q)
	with, join := "", ""
	if o.BySource && q.Sort == "" && len(q.Filter.IncludeTerms) == 1 {
		with = "query_term(term) AS (SELECT lower(?)), "
		join = " CROSS JOIN query_term"
		extra = p.portalRank()
		args = append([]any{q.Filter.IncludeTerms[0]}, args...)
		order = strings.Replace(order, "score DESC,", "score DESC, match_rank DESC,", 1)
	}
	// 窗口函数只处理已经聚合后的包，计数不依赖本页命中的成员数。
	stmt := "WITH " + with + `groups AS MATERIALIZED (
 SELECT ` + p.kind + ` AS kind,` + p.coordinate + ` AS coordinate,` + p.owner + ` AS owner, COUNT(*) AS files,
 COUNT(DISTINCT lower(` + p.version + `)) AS versions,MAX(updated_at) AS latest,` + score + " AS score" + extra + `
 FROM ` + p.source(q, o) + join + ` WHERE ` + where + ` GROUP BY 1,2,3
 ), counts AS (SELECT COUNT(*) AS packages, coalesce(sum(files),0) AS total FROM groups),
 page AS (SELECT * FROM groups ORDER BY ` + order + ` LIMIT ? OFFSET ?)
 SELECT kind,coordinate,owner,files,versions,latest,score,packages,total FROM page CROSS JOIN counts
 UNION ALL SELECT '','',0,0,0,'',X'00',packages,total FROM counts WHERE NOT EXISTS (SELECT 1 FROM page)`
	var heads []PackageHead
	if err := tx.SelectContext(ctx, &heads, stmt, append(args, q.Limit, q.Offset)...); err != nil {
		return nil, fmt.Errorf("查询制品索引：%w", err)
	}
	return heads, nil
}

func (p catalogPlan) members(ctx context.Context, tx *sqlx.Tx, q SearchAggregateQuery, o CatalogOptions, h *PackageHead) error {
	// 已按键缩小到单个包，不为每个包再次物化全文检索的候选集合。
	f := q.Filter
	if p.ready {
		f.UseFullTextIndex = false
	}
	where, args := p.filters(f, q.RepoIDs, o)
	where += " AND " + p.kind + "=?"
	args = append(args, h.Kind)
	source := p.from
	if p.ready {
		source = "asset_package p CROSS JOIN asset ON id=p.asset_id"
		if h.Kind == "file" && !o.BySource {
			source += " JOIN (SELECT id AS rid,name AS rname FROM repository) r ON rid=repository_id"
			where += " AND rname=? AND p.repo_id=rid"
		} else {
			where += " AND p.coordinate=?"
		}
	} else {
		where += " AND " + p.coordinate + "=?"
	}
	args = append(args, h.Coordinate)
	if o.BySource {
		if p.ready {
			where += " AND p.repo_id=?"
		} else {
			where += " AND repository_id=?"
		}
		args = append(args, h.Owner)
	}
	offset := 0
	if o.MemberPage > 1 && o.MemberPage-1 <= (h.Files-1)/MemberPageSize {
		offset = (o.MemberPage - 1) * MemberPageSize
	}
	stmt := `SELECT id,repository_id,path,blob_hash,size,content_type,sha1,md5,created_at,updated_at FROM ` + source + ` WHERE ` + where + ` ORDER BY path,id LIMIT ? OFFSET ?`
	return tx.SelectContext(ctx, &h.Members, stmt, append(args, MemberPageSize, offset)...)
}

func (r *AssetRepo) SearchCatalog(ctx context.Context, q SearchAggregateQuery, o CatalogOptions) (*CatalogPage, error) {
	out := &CatalogPage{}
	err := r.searchSnapshot(ctx, q.Filter, func(tx *sqlx.Tx, f SearchFilter) error {
		q.Filter = f
		ready, err := searchIndexReadyIn(tx)
		if err != nil {
			return err
		}
		plan := newCatalogPlan(ready, o.BySource)
		if ready && canUseHeads(f, q, o) {
			return plan.browse(ctx, tx, q, o, out)
		}
		if !q.SkipAssetRows {
			heads, err := plan.heads(ctx, tx, q, o)
			if err != nil {
				return err
			}
			// 空页使用同一物化结果中的计数行，无须重新聚合整仓。
			if len(heads) > 0 {
				out.Total = heads[0].Total
				out.PackageTotal = heads[0].Packages
				if heads[0].Files > 0 {
					out.Heads = heads
				}
			}
			for i := range out.Heads {
				if err := plan.members(ctx, tx, q, o, &out.Heads[i]); err != nil {
					return err
				}
			}
			// 管理端旧客户端仍能同时取得同一快照的文件页；门户只消费包页。
			if !o.BySource {
				out.Items, err = searchPageIn(ctx, tx, f, q.RepoIDs, q.Sort, q.Order, q.Limit, q.Offset)
				if err != nil {
					return err
				}
			}
		}
		if !q.SkipAssetRows && len(q.FacetIDs) == 1 && len(q.RepoIDs) == 1 && q.FacetIDs[0] == q.RepoIDs[0] {
			if out.Total > 0 {
				out.Facets = []SearchFacet{{RepositoryID: q.RepoIDs[0], Count: out.Total}}
			}
			return nil
		}
		where, args := plan.filters(f, q.FacetIDs, o)
		return tx.SelectContext(ctx, &out.Facets, `SELECT repository_id,COUNT(*) AS count FROM `+plan.source(q, o)+` WHERE `+where+` GROUP BY repository_id ORDER BY count DESC,repository_id`, args...)
	})
	return out, err
}

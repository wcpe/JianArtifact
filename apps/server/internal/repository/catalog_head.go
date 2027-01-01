package repository

import (
	"context"
	"github.com/jmoiron/sqlx"
	"strings"
)

// refreshPackageHeads 只重算本事务涉及的包，不按文件数累加水位，回填断点重复执行也幂等。
// 删除前已持有写事务，exclude 指向即将级联删除的唯一文件；0 表示写入/覆盖。
func refreshPackageHeads(tx sqlx.Ext, first, last, exclude int64) error {
	_, err := tx.Exec(`WITH changed AS MATERIALIZED (
 SELECT DISTINCT repo_id,kind,coordinate FROM asset_package WHERE asset_id BETWEEN ? AND ?
 )
 INSERT INTO asset_package_head(repo_id,kind,coordinate,files,versions,latest)
 SELECT c.repo_id,c.kind,c.coordinate,count(a.id),count(DISTINCT lower(p.version)) FILTER(WHERE a.id IS NOT NULL),
 coalesce(max(a.updated_at),'') FROM changed c
 CROSS JOIN asset_package p ON p.repo_id=c.repo_id AND p.kind=c.kind AND p.coordinate=c.coordinate
 LEFT JOIN asset a ON a.id=p.asset_id AND a.id<>?
 WHERE 1 GROUP BY 1,2,3
 ON CONFLICT(repo_id,kind,coordinate) DO UPDATE SET files=excluded.files,versions=excluded.versions,latest=excluded.latest`, first, last, exclude)
	if err != nil || exclude == 0 {
		return err
	}
	_, err = tx.Exec(`DELETE FROM asset_package_head WHERE files=0 AND (repo_id,kind,coordinate) IN
 (SELECT repo_id,kind,coordinate FROM asset_package WHERE asset_id=?)`, exclude)
	return err
}

// 首页与仅按来源/格式浏览不必再遍历 asset。计数、分面、深分页都读包级索引。
func canUseHeads(f SearchFilter, q SearchAggregateQuery, o CatalogOptions) bool {
	return o.BySource && !o.HideSnapshots && o.Version == "" && q.Sort != "path" && q.Sort != "repo" && q.Sort != "size" &&
		len(f.IncludeTerms)+len(f.ExcludeTerms)+len(f.IncludeExts)+len(f.ExcludeExts)+len(f.IncludeVersions)+len(f.ExcludeVersions) == 0
}

func headPredicate(ids []int64, o CatalogOptions) (string, []any) {
	where, args := buildSearchWhere(SearchFilter{}, ids)
	where = strings.ReplaceAll(where, "repository_id", "repo_id")
	if o.Kind != "" {
		where += " AND kind=?"
		args = append(args, o.Kind)
	}
	if o.Coordinate != "" {
		where += " AND coordinate=?"
		args = append(args, o.Coordinate)
	}
	return where, args
}

func (p catalogPlan) browse(ctx context.Context, tx *sqlx.Tx, q SearchAggregateQuery, o CatalogOptions, out *CatalogPage) error {
	where, args := headPredicate(q.FacetIDs, o)
	if err := tx.SelectContext(ctx, &out.Facets, `SELECT repo_id AS repository_id,sum(files) AS count FROM asset_package_head WHERE `+where+` GROUP BY repo_id ORDER BY count DESC,repo_id`, args...); err != nil {
		return err
	}
	if q.SkipAssetRows {
		return nil
	}
	where, args = headPredicate(q.RepoIDs, o)
	if err := tx.QueryRowxContext(ctx, `SELECT count(*),coalesce(sum(files),0) FROM asset_package_head WHERE `+where, args...).Scan(&out.PackageTotal, &out.Total); err != nil {
		return err
	}
	if q.Offset >= out.PackageTotal {
		return nil
	}
	order := "latest DESC,coordinate,kind,repo_id"
	if q.Sort == "name" {
		order = "coordinate,kind,repo_id"
		if q.Order == "desc" {
			order = "coordinate DESC,kind,repo_id"
		}
	}
	if q.Sort == "updated" && q.Order == "asc" {
		order = "latest,coordinate,kind,repo_id"
	}
	stmt := `SELECT repo_id AS owner,kind,coordinate,files,versions,latest FROM asset_package_head WHERE ` + where + ` ORDER BY ` + order + ` LIMIT ? OFFSET ?`
	if err := tx.SelectContext(ctx, &out.Heads, stmt, append(args, q.Limit, q.Offset)...); err != nil {
		return err
	}
	for i := range out.Heads {
		if err := p.members(ctx, tx, q, o, &out.Heads[i]); err != nil {
			return err
		}
	}
	return nil
}

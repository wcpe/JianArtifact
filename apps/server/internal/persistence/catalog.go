package persistence

import (
	"database/sql/driver"
	"strings"

	"modernc.org/sqlite"

	"github.com/wcpe/jianartifact/apps/server/internal/catalog"
)

// 仅用于回填间隙未建索引的行。投影与回退由同一解析器产生，不能少返回历史资产。
func init() {
	sqlite.MustRegisterDeterministicScalarFunction("catalog_field", 3, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		format, _ := args[0].(string)
		path, _ := args[1].(string)
		c := catalog.ParseCoordinates(format, path)
		switch args[2] {
		case "kind":
			return c.Kind, nil
		case "coordinate":
			if !c.HasPackage() {
				return path, nil
			}
			return c.Coordinate, nil
		default:
			return c.Version, nil
		}
	})
	sqlite.MustRegisterDeterministicScalarFunction("catalog_score", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		version, _ := args[0].(string)
		terms, _ := args[1].(string)
		return catalog.Score(strings.Split(terms, "\x00"), version), nil
	})
}

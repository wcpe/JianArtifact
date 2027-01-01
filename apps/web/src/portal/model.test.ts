import { describe, it, expect, vi, afterEach } from "vitest";
import {
  batch,
  channel,
  compareVersions,
  primaryFile,
  addItem,
  filterSnapshots,
  parseDependency,
  queryFor,
  groupHits,
  buildSnippet,
  assetUrl,
  splitCoordinate,
} from "./model";
import { request, setToken, getToken } from "../api/client";
import { isAdminPath, legacyAdminPath } from "../app/entry";
import type { SearchPackageFile, SearchPackage } from "../api/endpoints";
const file = (repository: string, path: string): SearchPackageFile => ({
  path,
  name: path.split("/").at(-1)!,
  repository,
  size: 2,
  sha1: "",
  updatedAt: "2026-01-01T00:00:00Z",
  fileKind: "jar",
});
const pack = (
  kind: SearchPackage["kind"],
  coordinate: string,
  version: string,
  files: SearchPackageFile[],
): SearchPackage => ({
  kind,
  coordinate,
  repositories: [],
  versionCount: 1,
  fileCount: files.length,
  latestUpdatedAt: "",
  bestPrecision: "none",
  topVersion: version,
  versions: [
    { version, files, precision: "none", fileCount: files.length, latestUpdatedAt: "", size: 2 },
  ],
});
describe("公开门户", () => {
  it("后台按完整首段分流，公开链接不进入管理面板", () => {
    expect(isAdminPath("/admin/repositories")).toBe(true);
    expect(isAdminPath("/administrator")).toBe(false);
    expect(legacyAdminPath("/repositories/a/acl")).toBe("/admin/repositories/a/acl");
    expect(legacyAdminPath("/account")).toBe("/admin/account");
    for (const p of ["/", "/search", "/repositories/a", "/p/a", "/repository/a/f"])
      expect(legacyAdminPath(p)).toBeNull();
  });
  it("依赖片段和坐标使用实际路径，保留排除条件", () => {
    expect(parseDependency('implementation("org.demo:tool:2.0")')?.q).toBe("org.demo:tool:2.0");
    expect(
      parseDependency(
        "<dependency><groupId>org.demo</groupId><artifactId>tool</artifactId><version>2.0</version></dependency>",
      )?.q,
    ).toBe("org.demo:tool:2.0");
    expect(parseDependency("pnpm add @demo/ui@1.0.0")?.q).toBe("@demo/ui@1.0.0");
    expect(queryFor("org.demo:tool:2.0")).toContain("org/demo/tool/");
    expect(queryFor("demo -format:maven ext:jar")).toBe("demo -format:maven ext:jar");
    expect(splitCoordinate("@demo/ui@1.0.0")?.version).toBe("1.0.0");
    expect(queryFor("repo:abc")).toBe("repo:abc");
  });
  it("同名多仓、指定历史版本、Raw 文件和作用域 npm 包分别识别", () => {
    const formats = new Map([
      ["releases", "maven"],
      ["mirror", "maven"],
      ["js", "npm"],
      ["docs", "raw"],
    ]);
    const packages = [
      pack("maven", "org.demo:tool", "1.0", [
        file("releases", "org/demo/tool/1.0/tool-1.0.jar"),
        file("mirror", "org/demo/tool/1.0/tool-1.0.jar"),
      ]),
      pack("npm", "@demo/ui", "", [file("js", "@demo/ui/-/ui-1.2.3.tgz")]),
      {
        ...pack("file", "docs", "", []),
        files: [file("docs", "a/readme.txt"), file("docs", "b/readme.txt")],
      },
    ];
    const rows = groupHits(packages, formats, "");
    expect(rows).toHaveLength(5);
    expect(new Set(rows.map((x) => x.id)).size).toBe(5);
    expect(groupHits(packages, formats, "org.demo:tool:1.0")).toHaveLength(2);
    expect(groupHits(packages, formats, "org.demo:tool:1.1")).toHaveLength(0);
    const pkg = groupHits(packages, formats, "@demo/ui@1.2.3")[0]!;
    expect(pkg.versions).toEqual(["1.2.3"]);
    expect(buildSnippet(pkg, "1.2.3", "pnpm")).toContain("pnpm add @demo/ui@1.2.3");
    expect(assetUrl("raw", "space repo", "a/b #?.txt")).toBe(
      "/repository/space%20repo/a/b%20%23%3F.txt",
    );
    expect(assetUrl("npm", "js", "@demo/ui/-/ui-1.2.3.tgz")).toBe(
      "/npm/js/%40demo/ui/-/ui-1.2.3.tgz",
    );
  });
  it("聚合隐藏独立索引，保留无坐标文件和单独检索的元数据", () => {
    const formats = new Map([["central", "maven"]]);
    const lib = pack("maven", "org.demo:tool", "1.0", [
      file("central", "org/demo/tool/1.0/tool-1.0.jar"),
    ]);
    const meta = {
      ...pack("file", "central", "", []),
      files: [file("central", "org/demo/tool/maven-metadata.xml.sha1")],
    };
    expect(groupHits([lib, meta], formats, "tool")).toHaveLength(1);
    expect(groupHits([meta], formats, "maven-metadata.xml")).toHaveLength(1);
  });
  it("清单替换同名依赖，排除快照后不产生空包", () => {
    const rows = groupHits(
      [
        pack("maven", "org.demo:tool", "1.0", [file("release", "org/demo/tool/1.0/tool-1.0.jar")]),
        pack("maven", "org.demo:tool", "2-SNAPSHOT", [
          file("snap", "org/demo/tool/2-SNAPSHOT/tool-2-20260401.120000-1.jar"),
        ]),
      ],
      new Map([
        ["release", "maven"],
        ["snap", "maven"],
      ]),
      "",
    );
    expect(filterSnapshots(rows)).toHaveLength(1);
    const items = addItem([{ a: rows[0]!, v: "1.0" }], { a: rows[1]!, v: "2-SNAPSHOT" });
    expect(items).toHaveLength(1);
    expect(batch(items, "Kotlin DSL")).toContain('implementation("org.demo:tool:2-SNAPSHOT")');
    expect(batch(items, "Maven")).not.toContain("<version>1.0</version>");
  });
  it("拒绝会被浏览器折叠到其他端点的文件路径", () => {
    expect(() => assetUrl("raw", "docs", "a/../../index.html")).toThrow();
  });
  afterEach(() => {
    vi.unstubAllGlobals();
    setToken(null);
  });
  it("匿名读取不发送管理令牌，匿名关闭的 401 不清除后台会话", async () => {
    setToken("sample-session");
    const mock = vi
      .fn()
      .mockResolvedValue(
        new Response(JSON.stringify({ error: { code: "unauthenticated" } }), { status: 401 }),
      );
    vi.stubGlobal("fetch", mock);
    const spy = vi.fn();
    window.addEventListener("jianartifact:auth-expired", spy);
    try {
      await expect(request("/public/repositories", { anonymous: true })).rejects.toMatchObject({
        status: 401,
      });
      expect(mock.mock.calls[0]?.[1]?.headers.Authorization).toBeUndefined();
      expect(mock.mock.calls[0]?.[1]?.credentials).toBe("omit");
      expect(spy).not.toHaveBeenCalled();
      expect(getToken()).toBe("sample-session");
    } finally {
      window.removeEventListener("jianartifact:auth-expired", spy);
    }
  });
});

describe("版本顺序与主文件", () => {
  it("区分候选版、稳定版、时间戳构建和数字段", () => {
    const vs = ["2.0.0-beta.2", "1.9", "2.0.0-rc1", "1.10", "2.0.0-beta.11", "2.0.0"];
    expect(vs.sort((a, b) => compareVersions(b, a))).toEqual([
      "2.0.0",
      "2.0.0-rc1",
      "2.0.0-beta.11",
      "2.0.0-beta.2",
      "1.10",
      "1.9",
    ]);
    expect(compareVersions("1.0.0", "1.0.0-alpha.10", true)).toBeGreaterThan(0);
    expect(compareVersions("1.0.0+build.9", "1.0.0+build.1", true)).toBe(0);
    expect(channel("1.0-20270101.000001-5")).toBe("snapshot");
  });
  it("单独的校验文件不是主文件", () => {
    const f = { ...file("repo", "org/demo/lib/1/lib-1.jar.sha1"), fileKind: "checksum" };
    const [row] = groupHits(
      [pack("maven", "org.demo:lib", "1", [f])],
      new Map([["repo", "maven"]]),
      "",
    );
    expect(primaryFile(row!, "1")).toBeUndefined();
  });
});

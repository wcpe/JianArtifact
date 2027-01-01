import type { SearchPackage, SearchPackageFile } from "../api/endpoints";
import { downloadUrl } from "../lib/coordinates";

export interface Artifact {
  id: string;
  name: string;
  repo: string;
  fmt: string;
  kind: "maven" | "npm" | "file";
  versions: string[];
  files: Record<string, SearchPackageFile[]>;
  date: string;
}
export type Tool = "Maven" | "Gradle" | "Kotlin DSL" | "npm" | "pnpm" | "yarn";
export type Item = { a: Artifact; v: string };
export const tools = (a: Artifact): Tool[] =>
  a.kind === "maven" ? ["Maven", "Gradle", "Kotlin DSL"] : ["npm", "pnpm", "yarn"];
export const short = (a: Artifact) =>
  a.kind === "maven"
    ? a.name.split(":").at(-1)!
    : a.kind === "file"
      ? a.name.split("/").at(-1)!
      : a.name;
export const coordinate = (a: Artifact, v: string) =>
  v ? a.name + (a.kind === "npm" ? "@" : ":") + v : a.name;
export const repoUrl = (fmt: string, repo: string) =>
  window.location.origin +
  (fmt === "npm" ? "/npm/" : "/repository/") +
  encodeURIComponent(repo) +
  "/";
export function safePath(path: string) {
  return (
    path.length > 0 &&
    path
      .split("/")
      .every((part) => part !== "" && part !== "." && part !== ".." && !part.includes("\\"))
  );
}
export function assetUrl(fmt: string, repo: string, path: string) {
  if (!safePath(repo) || repo.includes("/") || !safePath(path))
    throw new Error("Invalid asset path");
  const url = downloadUrl(repo, path);
  return fmt === "npm" ? url.replace(/^\/repository\//, "/npm/") : url;
}
export const fileUrl = (a: Artifact, f: SearchPackageFile) => assetUrl(a.fmt, a.repo, f.path);
export function buildSnippet(a: Artifact, v: string, tool: Tool) {
  if (a.kind === "file" || !v)
    return window.location.origin + assetUrl(a.fmt, a.repo, a.files[v]![0]!.path);
  if (a.kind === "npm")
    return (
      (tool === "npm" ? "npm install " : tool + " add ") +
      coordinate(a, v) +
      " --registry=" +
      repoUrl(a.fmt, a.repo)
    );
  if (tool === "Gradle") return "implementation '" + coordinate(a, v) + "'";
  if (tool === "Kotlin DSL") return 'implementation("' + coordinate(a, v) + '")';
  return (
    "<dependency>\n  <groupId>" +
    a.name.split(":")[0] +
    "</groupId>\n  <artifactId>" +
    short(a) +
    "</artifactId>\n  <version>" +
    v +
    "</version>\n</dependency>"
  );
}
export function batch(items: Item[], tool: Tool) {
  if (!items.length) return "";
  if (items[0]!.a.kind === "npm") {
    // 不同 registry 必须分别安装，避免将内部包名发送给错误的仓库。
    const groups = new Map<string, string[]>();
    for (const { a, v } of items) {
      const host = repoUrl("npm", a.repo);
      groups.set(host, [...(groups.get(host) ?? []), coordinate(a, v)]);
    }
    return [...groups]
      .map(
        ([registry, names]) =>
          (tool === "npm" ? "npm install " : tool + " add ") +
          names.join(" ") +
          " --registry=" +
          registry,
      )
      .join("\n");
  }
  const content = items
    .map(({ a, v }) =>
      buildSnippet(a, v, tool)
        .split("\n")
        .map((l) => "  " + l)
        .join("\n"),
    )
    .join("\n");
  return tool === "Maven"
    ? "<dependencies>\n" + content + "\n</dependencies>"
    : "dependencies {\n" + content + "\n}";
}
export function parseDependency(text: string): { q: string; tool: Tool } | null {
  const t = text.trim();
  if (/^<dependency[\s>]/.test(t) && !t.includes("<!")) {
    const x = new DOMParser().parseFromString(t, "application/xml");
    if (x.querySelector("parsererror")) return null;
    const [g, a, v] = ["groupId", "artifactId", "version"].map((k) =>
      x.querySelector("dependency > " + k)?.textContent?.trim(),
    );
    if (g && a && [g, a, v].every((i) => !i || /^[\w.-]+$/.test(i)))
      return { q: [g, a, v].filter(Boolean).join(":"), tool: "Maven" };
  }
  const g = t.match(
    /^(?:implementation|api|compileOnly|testImplementation|runtimeOnly)\s*\(?\s*["']([\w.-]+:[\w.-]+:[\w.+-]+)["']\s*\)?;?$/,
  );
  if (g) return { q: g[1]!, tool: t.includes('("') ? "Kotlin DSL" : "Gradle" };
  const n = t.match(
    /^(npm|pnpm|yarn)\s+(?:install|add|i)\s+((?:@[\w.-]+\/)?[\w.-]+(?:@[\w.+-]+)?)(?:\s+--registry=\S+)?$/,
  );
  return n ? { q: n[2]!, tool: n[1] as Tool } : null;
}
export function splitCoordinate(q: string) {
  const t = q.trim();
  if (/^-?(?:repo|ext|format|version):/i.test(t)) return null;
  const gav = t.match(/^([\w.-]+):([\w.-]+)(?::([\w.+-]+))?$/);
  if (gav)
    return {
      kind: "maven",
      name: gav[1] + ":" + gav[2],
      version: gav[3],
      path: gav[1]!.replaceAll(".", "/") + "/" + gav[2] + "/",
    };
  const npm = t.match(/^((?:@[\w.-]+\/)?[\w.-]+)@([\w.+-]+)$/);
  if (npm) return { kind: "npm", name: npm[1]!, version: npm[2], path: npm[1] + "/" };
  return null;
}
export function queryFor(q: string) {
  const c = splitCoordinate(q);
  if (c)
    return c.path + (c.kind === "maven" && c.version ? c.version + "/" : "") + " format:" + c.kind;
  return q.trim();
}
export function groupHits(
  packages: SearchPackage[],
  formats: ReadonlyMap<string, string>,
  q: string,
): Artifact[] {
  const exact = splitCoordinate(q),
    map = new Map<string, Artifact>();
  function add(kind: Artifact["kind"], name: string, v: string, f: SearchPackageFile) {
    const repo = f.repository,
      fmt = formats.get(repo);
    if (!fmt || !safePath(f.path)) return;
    if (
      exact &&
      (exact.kind !== kind || exact.name !== name || (exact.version && exact.version !== v))
    )
      return;
    const id = JSON.stringify([repo, kind, name]);
    let a = map.get(id);
    if (!a) {
      a = {
        id,
        name,
        repo,
        fmt,
        kind,
        versions: [],
        files: Object.create(null) as Artifact["files"],
        date: f.updatedAt,
      };
      map.set(id, a);
    }
    if (!a.files[v]) {
      a.files[v] = [];
      a.versions.push(v);
    }
    a.files[v]!.push(f);
    if (f.updatedAt > a.date) a.date = f.updatedAt;
  }
  for (const pkg of packages) {
    if (pkg.kind === "file") {
      for (const f of pkg.files ?? []) add("file", f.path, "", f);
      continue;
    }
    for (const group of pkg.versions ?? [])
      for (const f of group.files ?? []) {
        let v = group.version;
        // scoped tarball 的版本只在文件名里。packument 不能当成具体可安装版本。
        if (pkg.kind === "npm" && !v && f.path.startsWith(pkg.coordinate + "/-/")) {
          const prefix = pkg.coordinate.split("/").at(-1)! + "-";
          if (f.name.startsWith(prefix) && f.name.endsWith(".tgz"))
            v = f.name.slice(prefix.length, -4);
        }
        const valid =
          pkg.kind === "maven"
            ? /^[\w.-]+:[\w.-]+$/.test(pkg.coordinate)
            : /^(?:@[\w.-]+\/)?[\w.-]+$/.test(pkg.coordinate) && !pkg.coordinate.startsWith("-");
        if (!v || !valid || !/^[\w.+-]+$/.test(v)) {
          add("file", f.path, "", f);
          continue;
        }
        add(pkg.kind, pkg.coordinate, v, f);
      }
  }
  // 包视图不重复列出已归组制品的索引、校验文件。明确查找元数据时仍可见。
  const grouped = new Set(
    [...map.values()].filter((a) => a.kind !== "file").map((a) => JSON.stringify([a.repo, a.name])),
  );
  const rows = [...map.values()].filter((a) => {
    if (a.kind !== "file") return true;
    if (a.fmt === "npm" && grouped.has(JSON.stringify([a.repo, a.name]))) return false;
    if (
      a.fmt !== "maven" ||
      !/\bmaven-metadata\.xml(?:\.(?:sha1|sha256|sha512|md5|asc))?$/.test(a.name)
    )
      return true;
    const parts = a.name.split("/");
    const artifact = parts.at(-2);
    return !grouped.has(JSON.stringify([a.repo, parts.slice(0, -2).join(".") + ":" + artifact]));
  });
  for (const a of rows)
    if (a.kind !== "file") a.versions.sort((l, r) => compareVersions(r, l, a.kind === "npm"));
  return rows;
}
// 版本号各段按数值比较，预发布标记单独排序。npm 构建元数据不参与优先级。
export function compareVersions(left: string, right: string, npm = false) {
  const tokens = (s: string) => {
    if (!npm) return s.toLowerCase().match(/\d+|[a-z]+/g) ?? [];
    const precedence = s.split("+")[0]!;
    const dash = precedence.indexOf("-");
    return dash < 0
      ? precedence.split(".")
      : [...precedence.slice(0, dash).split("."), ...precedence.slice(dash + 1).split(".")];
  };
  const a = tokens(left),
    b = tokens(right);
  const weight = (s: string) => {
    if (npm) return 0;
    const ranks: Record<string, number> = {
      alpha: -5,
      a: -5,
      beta: -4,
      b: -4,
      milestone: -3,
      m: -3,
      rc: -2,
      cr: -2,
      snapshot: -1,
      ga: 0,
      final: 0,
      release: 0,
      sp: 1,
    };
    return Object.hasOwn(ranks, s) ? ranks[s]! : 2;
  };
  for (let i = 0; i < Math.max(a.length, b.length); i++) {
    const x = a[i],
      y = b[i];
    if (x === y) continue;
    if (x == null || y == null) {
      const rest = x ?? y!,
        sign = x == null ? -1 : 1;
      if (npm) return sign * (i === 3 ? -1 : 1);
      const n = /^\d+$/.test(rest) ? Number(rest) : weight(rest);
      if (!n) continue;
      return sign * n;
    }
    const xn = /^\d+$/.test(x),
      yn = /^\d+$/.test(y);
    if (xn && yn) {
      const order = x.length - y.length || x.localeCompare(y);
      if (order) return order;
    } else if (xn !== yn) return xn === npm ? -1 : 1;
    else if (weight(x) !== weight(y)) return weight(x) - weight(y);
    else if (npm || weight(x) === 2) return x < y ? -1 : 1;
  }
  return 0;
}
export function channel(v: string) {
  if (/(?:-SNAPSHOT|-\d{8}\.\d{6}-\d+)$/i.test(v)) return "snapshot";
  return /(?:^|[.-])(?:alpha|beta|rc|cr|preview|milestone|m|dev|ea|pre|a|b)\d*(?:[.-]|$)/i.test(v)
    ? "candidate"
    : "release";
}
export function primaryFile(a: Artifact, v: string) {
  return a.files[v]?.find(
    (f) =>
      a.kind === "file" ||
      ["jar", "war", "tgz"].includes(f.fileKind) ||
      /\.(aar|ear)$/i.test(f.name),
  );
}
export function chooseFile(a: Artifact, v: string) {
  const files = a.files[v]!;
  return primaryFile(a, v) ?? files[0]!;
}
export function filterSnapshots(rows: Artifact[]) {
  return rows.flatMap((a) => {
    const versions = a.versions.filter((v) => !/-SNAPSHOT$/i.test(v));
    return versions.length ? [{ ...a, versions }] : [];
  });
}
export function addItem(items: Item[], next: Item) {
  const { a } = next;
  return [
    ...items.filter(
      (i) =>
        !(i.a.name === a.name && i.a.kind === a.kind && (a.kind !== "file" || a.repo === i.a.repo)),
    ),
    next,
  ];
}
export const packageLink = (a: Artifact, v: string) =>
  "/search?" + new URLSearchParams({ repo: a.repo, kind: a.kind, package: a.name, v }).toString();
export const browseLink = (repo: string, path?: string) =>
  "/repositories/" +
  encodeURIComponent(repo) +
  (path ? "?highlight=" + encodeURIComponent(path) : "");

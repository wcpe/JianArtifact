import { http, HttpResponse } from "msw";
import { screen, fireEvent, waitFor } from "@testing-library/react";
import { server } from "@jianartifact/devmock/node";
import { it, expect } from "vitest";
import { renderWithProviders } from "./harness";
import { MavenPackageBatchPanel } from "../src/components/maintenance/MavenPackageBatchPanel";
import {
  calendarRangeUTC,
  exactTime,
  formatUtcToLocal,
  lastIncludedDay,
  localMidnight,
} from "../src/lib/timeFormat";

it("清理严格早于本地日期零点，版本更新时间转换为相同的本地时间", async () => {
  const requests: string[] = [];
  server.use(
    http.get("*/api/v1/repositories/demo/maven-packages/search", ({ request }) => {
      requests.push(new URL(request.url).searchParams.get("updatedBefore") ?? "");
      return HttpResponse.json({
        versions: [
          {
            coordinate: { groupId: "sample", artifactId: "client", version: "3.0" },
            updatedAt: "2026-02-28 20:05:01",
            fileCount: 1,
            bytes: 1,
          },
        ],
        totalVersions: 1,
        matchedBytes: 1,
        truncated: false,
      });
    }),
  );
  renderWithProviders(
    <MavenPackageBatchPanel repositories={[{ name: "demo" }]} onTrashed={() => {}} />,
    { authenticated: true },
  );
  fireEvent.change(screen.getByLabelText("groupId"), { target: { value: "sample" } });
  fireEvent.change(screen.getByLabelText("更新时间早于"), { target: { value: "2026-03-02" } });
  fireEvent.click(screen.getByRole("button", { name: /搜/ }));
  await waitFor(() => expect(requests.length).toBe(1));
  expect(requests[0]).toBe(new Date(2026, 2, 2).toISOString().slice(0, 19).replace("T", " "));
  expect(await screen.findByText(formatUtcToLocal("2026-02-28 20:05:01"))).toBeTruthy();
});

it("本地日历闭区间变成 UTC 半开区间，跨月及无效日期不混淆", () => {
  const range = calendarRangeUTC("2026-02-28", "2026-03-01")!;
  expect(range).toEqual({
    from: new Date(2026, 1, 28).toISOString(),
    to: new Date(2026, 2, 2).toISOString(),
  });
  expect(lastIncludedDay(range.to)).toBe("2026-03-01");
  expect(calendarRangeUTC("2026-05-04", "2026-05-04")?.to).toBe(new Date(2026, 4, 5).toISOString());
  expect(localMidnight("2026-02-29")).toBeNull();
  expect(exactTime("2026-02-28 20:05:01")).toBe(exactTime("2026-03-01T04:05:01+08:00"));
});

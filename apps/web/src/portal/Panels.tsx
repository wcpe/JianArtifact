import { useEffect, useRef, useState } from "react";
import {
  Accordion,
  ActionIcon,
  Anchor,
  Box,
  Button,
  CloseButton,
  Code,
  Combobox,
  Divider,
  Group,
  Highlight,
  Kbd,
  Modal,
  Paper,
  Pagination,
  ScrollArea,
  SegmentedControl,
  Select,
  Stack,
  Text,
  Textarea,
  TextInput,
  ThemeIcon,
  Title,
  useCombobox,
} from "@mantine/core";
import { useClipboard, useHotkeys } from "@mantine/hooks";
import {
  IconArrowLeft,
  IconBrandNpm,
  IconCode,
  IconCommand,
  IconCornerDownLeft,
  IconFile,
  IconPackage,
  IconSearch,
  IconStack2,
  IconX,
} from "@tabler/icons-react";
import { usePortal, useLabels, useResults } from "./context";
import {
  assetUrl,
  buildSnippet,
  chooseFile,
  primaryFile,
  parseDependency,
  tools,
  batch,
  short,
  repoUrl,
  type Tool,
} from "./model";
import { Add, Copy, Download, Mark, Snippets, State, Versions, Address } from "./Common";

type Panel = { close: () => void };
export function Quick({ close }: Panel) {
  const t = useLabels(),
    { details, small, tool, chooseTool } = usePortal();
  const [q, setQuery] = useState(""),
    [fmt, setFormat] = useState("all"),
    [chosen, setChoice] = useState(""),
    [selected, setVersion] = useState("");
  const input = useRef<HTMLInputElement>(null);
  const [page, setPage] = useState(1);
  const result = useResults(q, { page, pageSize: 12, kind: fmt === "all" ? undefined : fmt });
  const list = result.data?.rows ?? [];
  const pages = Math.ceil((result.data?.total ?? 0) / 12);
  const a = list.find((x) => x.id === chosen);
  const combo = useCombobox({
    opened: !a,
    loop: true,
    scrollBehavior: "instant",
    onOpenedChange: (open) => {
      if (open) setChoice("");
      else close();
    },
  });
  useEffect(() => {
    if (!a && list.length) {
      const id = requestAnimationFrame(() => {
        combo.resetSelectedOption();
        combo.selectFirstOption();
      });
      return () => cancelAnimationFrame(id);
    }
  }, [q, fmt, chosen, list.length]);
  const pick = (id: string) => {
    setChoice(id);
    setVersion("");
    input.current?.blur();
  };
  const again = () => {
    setChoice("");
    input.current?.focus();
    input.current?.select();
  };
  const v = selected || a?.versions[0] || "",
    f = a ? chooseFile(a, v) : null;
  const cb = useClipboard({ timeout: 1400 });
  useHotkeys(
    [
      [
        "mod+Enter",
        () => {
          if (a && primaryFile(a, v)) cb.copy(buildSnippet(a, v, tool(a)));
        },
      ],
    ],
    [],
  );
  return (
    <div className="cmd quick">
      <Group justify="space-between" gap="xs">
        <Group gap={8}>
          <IconCommand size={19} />
          <Title order={4}>{t("quick")}</Title>
        </Group>
        <CloseButton onClick={close} aria-label={t("close")} />
      </Group>
      <Paper className="commandPanel">
        <Combobox store={combo} onOptionSubmit={pick} withinPortal={false}>
          <Combobox.EventsTarget>
            <TextInput
              size="lg"
              autoComplete="off"
              aria-label={t("quick")}
              className="cmdInput"
              data-autofocus
              value={q}
              placeholder={t(small ? "compact" : "search")}
              ref={input}
              onChange={(e) => {
                setChoice("");
                setPage(1);
                setQuery(e.currentTarget.value);
              }}
              onPaste={(e) => {
                const d = parseDependency(e.clipboardData.getData("text"));
                if (d) {
                  e.preventDefault();
                  setPage(1);
                  setQuery(d.q);
                  setFormat("all");
                  setChoice("");
                  chooseTool(d.tool);
                }
              }}
              leftSection={<IconSearch size={22} />}
              rightSection={
                q ? (
                  <CloseButton
                    aria-label={t("clear")}
                    onClick={() => {
                      setPage(1);
                      setQuery("");
                      again();
                    }}
                  />
                ) : (
                  <Kbd>Esc</Kbd>
                )
              }
            />
          </Combobox.EventsTarget>
          {!a && (
            <>
              <Group px="lg" py="sm" justify="space-between">
                <Text size="xs" c="dimmed">
                  {t(q ? "results" : "recent")}
                </Text>
                <SegmentedControl
                  size="xs"
                  data={[
                    { value: "all", label: t("all") },
                    { value: "maven", label: "Maven" },
                    { value: "npm", label: "npm" },
                    { value: "file", label: t("files") },
                  ]}
                  value={fmt}
                  onChange={(s) => {
                    setPage(1);
                    setFormat(s);
                    input.current?.focus();
                  }}
                />
              </Group>
              <ScrollArea.Autosize mah={small ? 340 : 392} type="auto" offsetScrollbars="y">
                <Combobox.Options aria-label={t("results")}>
                  {!list.length && (
                    <State
                      empty={result.data ? t("empty") : undefined}
                      error={result.error}
                      retry={result.retry}
                    />
                  )}
                  {list.map((x) => (
                    <Combobox.Option value={x.id} key={x.id} className="cmdOption">
                      <Group wrap="nowrap" gap={12}>
                        <ThemeIcon
                          variant="light"
                          size={35}
                          color={x.kind === "npm" ? "orange" : x.kind === "file" ? "cyan" : "teal"}
                        >
                          {x.kind === "npm" ? (
                            <IconBrandNpm />
                          ) : x.kind === "file" ? (
                            <IconFile />
                          ) : (
                            <IconPackage />
                          )}
                        </ThemeIcon>
                        <div className="flex1">
                          <Highlight highlight={q.trim()} fw={550} size="sm" className="wraptext">
                            {x.name}
                          </Highlight>
                          <Text c="dimmed" size="xs">
                            {x.repo}
                          </Text>
                        </div>
                        {x.versions[0] && <Code>{x.versions[0]}</Code>}
                        <span className="enter">
                          <IconCornerDownLeft size={16} />
                        </span>
                      </Group>
                    </Combobox.Option>
                  ))}
                </Combobox.Options>
              </ScrollArea.Autosize>
              {pages > 1 && (
                <Pagination
                  size="xs"
                  my="sm"
                  mx="md"
                  total={pages}
                  value={page}
                  onChange={(n) => {
                    setPage(n);
                    input.current?.focus();
                  }}
                />
              )}
            </>
          )}
        </Combobox>
        {a && f && (
          <Stack className="commandPicked" p={small ? "md" : "xl"} gap="lg">
            <Group justify="space-between">
              <Group gap={10}>
                <Mark a={a} />
                <div className="min0">
                  <Text fw={600} ff="monospace" className="wraptext">
                    {a.name}
                  </Text>
                  <Text size="xs" c="dimmed">
                    {a.repo}
                  </Text>
                </div>
              </Group>
              <Versions a={a} v={v} onChange={setVersion} />
            </Group>
            <Snippets a={a} v={v} />
            <Group justify="space-between">
              <Button
                variant="subtle"
                color="gray"
                onClick={again}
                leftSection={<IconArrowLeft size={15} />}
                size="xs"
              >
                {t("again")}
              </Button>
              <Group gap="xs">
                <Button
                  size="xs"
                  variant="default"
                  onClick={() => {
                    close();
                    details(a, v);
                  }}
                >
                  {t("detail")}
                </Button>
                {primaryFile(a, v) && <Add a={a} v={v} />}
                {primaryFile(a, v) && (
                  <Download url={assetUrl(a.fmt, a.repo, f.path)} name={f.name} />
                )}
              </Group>
            </Group>
            {cb.error && (
              <Textarea
                readOnly
                label={t("copyFallback")}
                onFocus={(e) => e.currentTarget.select()}
                value={buildSnippet(a, v, tool(a))}
              />
            )}
            {cb.copied && (
              <Text c="teal.3" size="sm">
                {t("copied")}
              </Text>
            )}
          </Stack>
        )}
        <Group className="cmdHelp" justify="space-between">
          <Group gap={8}>
            {!a ? (
              <>
                <Kbd>↑</Kbd>
                <Kbd>↓</Kbd>
                {t("move")} <Kbd>Enter</Kbd>
                {t("choose")}
              </>
            ) : (
              <>
                <Kbd>Ctrl ↵</Kbd>
                {t("copy")}
              </>
            )}
          </Group>
          <Group gap={7}>
            <Kbd>Esc</Kbd>
            {t("close")}
          </Group>
        </Group>
      </Paper>
    </div>
  );
}

export function Basket({ close }: Panel) {
  const { kit, setKit, tool, chooseTool, details, repos } = usePortal(),
    t = useLabels();
  const items = kit.filter((x) => repos.some((r) => r.name === x.a.repo));
  return (
    <Stack gap="md" className="kitSide">
      <Group justify="space-between" wrap="nowrap">
        <Group gap={8}>
          <IconStack2 size={21} />
          <Text fw={600}>{t("total", { count: items.length })}</Text>
        </Group>
        <Button
          size="compact-xs"
          variant="subtle"
          color="gray"
          disabled={!items.length}
          onClick={() => setKit([])}
        >
          {t("clear")}
        </Button>
      </Group>
      <Divider />
      {!items.length ? (
        <Text c="dimmed" size="sm">
          {t("emptyKit")}
        </Text>
      ) : (
        ["maven", "npm", "file"].map((kind) => {
          const arr = items.filter((x) => x.a.kind === kind);
          if (!arr[0]) return null;
          const a = arr[0].a,
            raw = kind === "file";
          const code = raw ? "" : batch(arr, tool(a));
          return (
            <Stack key={kind} gap="sm">
              <Group justify="space-between">
                <Text size="sm" fw={600}>
                  {raw ? t("files") : kind === "maven" ? "Maven" : "npm"} · {arr.length}
                </Text>
                {!raw && (
                  <Select
                    aria-label={t("usage")}
                    w={124}
                    size="xs"
                    allowDeselect={false}
                    value={tool(a)}
                    data={tools(a)}
                    onChange={(n) => {
                      if (n) chooseTool(n as Tool);
                    }}
                  />
                )}
              </Group>
              {arr.map(({ a: x, v }) => (
                <Group key={x.id} wrap="nowrap" gap={6}>
                  <Box className="flex1">
                    <Anchor
                      component="button"
                      size="sm"
                      fw={600}
                      ta="left"
                      className="wraptext"
                      onClick={() => {
                        close();
                        details(x, v);
                      }}
                    >
                      {short(x)}
                    </Anchor>
                    <Text size="xs" c="dimmed" truncate>
                      {raw ? x.name : x.repo}
                    </Text>
                  </Box>
                  {raw ? (
                    <Download url={assetUrl(x.fmt, x.repo, x.name)} name={short(x)} tiny />
                  ) : (
                    <Versions
                      a={x}
                      v={v}
                      onChange={(n) =>
                        setKit((old) => old.map((i) => (i.a.id === x.id ? { a: x, v: n } : i)))
                      }
                    />
                  )}
                  <ActionIcon
                    color="gray"
                    variant="subtle"
                    aria-label={t("remove") + " " + short(x)}
                    onClick={() => setKit((old) => old.filter((i) => i.a.id !== x.id))}
                  >
                    <IconX size={15} />
                  </ActionIcon>
                </Group>
              ))}
              {!raw && (
                <>
                  <Copy label={t("copyConfig") + " · " + tool(a)} value={code} primary />
                  <Accordion defaultValue="snippet" variant="contained" radius="md">
                    <Accordion.Item value="snippet">
                      <Accordion.Control icon={<IconCode size={16} />}>
                        {t("config")}
                      </Accordion.Control>
                      <Accordion.Panel>
                        <Code block className="codewrap">
                          {code}
                        </Code>
                      </Accordion.Panel>
                    </Accordion.Item>
                  </Accordion>
                </>
              )}
              <Divider />
            </Stack>
          );
        })
      )}
      <Text size="xs" c="dimmed">
        {t("kitHelp")}
      </Text>
    </Stack>
  );
}

export function Paste({
  opened,
  close,
  submit,
}: Panel & { opened: boolean; submit: (s: string) => void }) {
  const [text, set] = useState(""),
    t = useLabels();
  useEffect(() => {
    if (opened) set("");
  }, [opened]);
  const x = parseDependency(text);
  return (
    <Modal opened={opened} onClose={close} title={t("paste")} centered size="lg">
      <Stack>
        <Text size="sm" c="dimmed">
          {t("pasteHint")}
        </Text>
        <Textarea
          aria-label={t("usage")}
          placeholder="implementation(…)"
          autosize
          minRows={6}
          maxRows={11}
          data-autofocus
          value={text}
          onChange={(e) => set(e.currentTarget.value)}
          styles={{ input: { fontFamily: "monospace" } }}
        />
        {x ? (
          <Code className="wraptext">{x.q}</Code>
        ) : text ? (
          <Text size="sm" c="orange.8">
            {t("pasteError")}
          </Text>
        ) : null}
        <Group justify="flex-end">
          <Button variant="default" onClick={close}>
            {t("cancel")}
          </Button>
          <Button
            disabled={!x}
            onClick={() => {
              submit(text);
              close();
            }}
            leftSection={<IconSearch size={16} />}
          >
            {t("find")}
          </Button>
        </Group>
      </Stack>
    </Modal>
  );
}
export function Guide() {
  const { repos } = usePortal(),
    t = useLabels();
  return (
    <Stack>
      <Text size="sm" c="dimmed">
        {t("copyHint")}
      </Text>
      {repos
        .filter((r) => r.format === "maven" || r.format === "npm")
        .map((r) => (
          <Stack key={r.name} gap={6}>
            <Text fw={600} size="sm">
              {r.name} · {r.format}
            </Text>
            <Address value={repoUrl(r.format, r.name)} />
          </Stack>
        ))}
      <Divider />
      <Text size="sm">{t("onlyText")}</Text>
    </Stack>
  );
}

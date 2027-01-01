import { useEffect, useLayoutEffect, useRef, useState } from "react";
import {
  Button,
  CloseButton,
  Combobox,
  Group,
  Kbd,
  Loader,
  Stack,
  Text,
  TextInput,
  useCombobox,
} from "@mantine/core";
import { IconSearch } from "@tabler/icons-react";
import { useLabels, usePortal } from "./context";
import { type Artifact, parseDependency, type Tool } from "./model";

type Props = {
  value: string;
  rows: Artifact[];
  onChange: (v: string) => void;
  onSource: (v: string) => void;
  paste: (v: string, tool: Tool) => void;
  submit: () => void;
};
export function QueryBox({ value, rows, onChange, onSource, paste, submit }: Props) {
  const t = useLabels();
  const { repos, small } = usePortal();
  const [draft, setDraft] = useState<string>();
  const [invalid, setInvalid] = useState(false);
  const input = useRef<HTMLInputElement>(null);
  const composing = useRef(false);
  const box = useCombobox({ onDropdownClose: () => box.resetSelectedOption() });
  useLayoutEffect(() => {
    const root = document.getElementById("root");
    if (root?.dataset.restoreSearch) {
      delete root.dataset.restoreSearch;
      input.current?.focus();
    }
  }, []);
  const text = value.trim().toLowerCase();
  const groups = [
    {
      title: t("suggestPackages"),
      items: [...new Set(rows.filter((a) => a.kind !== "file").map((a) => a.name))].slice(0, 3),
    },
    {
      title: t("suggestRepo"),
      items: repos
        .filter((r) => r.name.toLowerCase().includes(text))
        .slice(0, 3)
        .map((r) => r.name),
    },
    {
      title: t("suggestFiles"),
      items: rows
        .filter((a) => a.kind === "file")
        .slice(0, 3)
        .map((a) => a.name),
    },
  ];
  const options = groups.flatMap((g, i) => g.items.map((name) => ({ name, group: i })));
  const visible = box.dropdownOpened && !composing.current && !!text && options.length > 0;
  const edit = (s: string) => {
    setInvalid(false);
    onChange(s);
    box.resetSelectedOption();
    if (s.trim()) box.openDropdown();
    else box.closeDropdown();
  };
  return (
    <Combobox
      store={box}
      withinPortal={false}
      onOptionSubmit={(v) => {
        const pick = options[Number(v)];
        if (!pick) return;
        if (pick.group === 1) onSource(pick.name);
        else onChange(pick.name);
        box.closeDropdown();
      }}
    >
      <Combobox.Target>
        <TextInput
          ref={input}
          data-search-field
          className="finder"
          enterKeyHint="search"
          size="md"
          value={draft ?? value}
          autoComplete="off"
          spellCheck={false}
          aria-label={t("search")}
          placeholder={t(small ? "compact" : "search")}
          leftSection={<IconSearch size={18} />}
          onCompositionStart={() => {
            composing.current = true;
            box.closeDropdown();
          }}
          onCompositionEnd={(e) => {
            composing.current = false;
            setDraft(undefined);
            edit(e.currentTarget.value);
          }}
          onChange={(e) => {
            if (composing.current) setDraft(e.currentTarget.value);
            else edit(e.currentTarget.value);
          }}
          onKeyDownCapture={(e) => {
            if (composing.current || e.nativeEvent.isComposing || e.keyCode === 229) {
              e.stopPropagation();
              return;
            }
            if (e.key === "Escape") {
              box.closeDropdown();
              setInvalid(false);
            }
            if (e.key === "Enter" && (!visible || box.getSelectedOptionIndex() < 0)) {
              e.preventDefault();
              e.stopPropagation();
              box.closeDropdown();
              submit();
            }
          }}
          onBlur={() => box.closeDropdown()}
          onPaste={(e) => {
            const raw = e.clipboardData.getData("text"),
              parsed = parseDependency(raw);
            if (parsed) {
              e.preventDefault();
              box.closeDropdown();
              setInvalid(false);
              paste(parsed.q, parsed.tool);
            } else if (
              raw.includes("\n") ||
              /^\s*(?:<|npm |pnpm |yarn |implementation)/.test(raw)
            ) {
              e.preventDefault();
              setInvalid(true);
              box.closeDropdown();
            }
          }}
          error={invalid ? t("pasteError") : undefined}
          rightSection={
            value ? (
              <CloseButton
                aria-label={t("clear")}
                onClick={() => {
                  edit("");
                  input.current?.focus();
                }}
              />
            ) : small ? null : (
              <Kbd size="xs">/</Kbd>
            )
          }
        />
      </Combobox.Target>
      <Combobox.Dropdown hidden={!visible} mah="min(45dvh,350px)" style={{ overflowY: "auto" }}>
        <Combobox.Options aria-label={t("results")}>
          {groups.map(
            (group, i) =>
              group.items.length > 0 && (
                <Combobox.Group key={i} label={group.title}>
                  {options.map(
                    (item, j) =>
                      item.group === i && (
                        <Combobox.Option key={j} value={String(j)} className="wraptext">
                          {item.name}
                        </Combobox.Option>
                      ),
                  )}
                </Combobox.Group>
              ),
          )}
        </Combobox.Options>
      </Combobox.Dropdown>
    </Combobox>
  );
}

export function Waiting({
  cancel,
  cancelled,
  retry,
}: {
  cancel: () => void;
  cancelled: boolean;
  retry: () => void;
}) {
  const t = useLabels();
  const [seconds, setSeconds] = useState(0);
  useEffect(() => {
    if (cancelled) return;
    const start = performance.now();
    const timer = setInterval(
      () => setSeconds(Math.floor((performance.now() - start) / 1000)),
      1000,
    );
    return () => clearInterval(timer);
  }, [cancelled]);
  return (
    <Stack align="center" py="xl">
      <Text role="status" size="sm">
        {cancelled ? t("stopped") : t("searching")}
      </Text>
      <Group gap="xs">
        {!cancelled && <Loader size="xs" />}
        {!cancelled && seconds > 0 && <Text size="sm">{t("elapsed", { seconds })}</Text>}
        <Button size="xs" variant="default" onClick={cancelled ? retry : cancel}>
          {t(cancelled ? "retry" : "cancel")}
        </Button>
      </Group>
    </Stack>
  );
}

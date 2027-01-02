// 搜索框的候选下拉（规格 docs/specs/search-index-and-performance.md §3.9）。
//
// 这里刻意把「输入框 + 下拉」封成一个自管请求的组件，而不是继续在 SearchPage 里堆状态：
//   - 请求生命周期（防抖 / 中止 / 乱序保护）只属于这一块，与结果区的 useAsync（的
//     进度与取消）完全无关，混在一处会让两条 cancellation 语义互相干扰；
//   - 下拉的开合、高亮与键盘导航是一组必须同源的状态，拆开就会出现「高亮在、面板已关」。
//
// 三条硬约束（规格 §3.9）：
//  1. **防抖 ≤ 300ms**：连续键入只发最后一次请求；去空白后长度 < 2 不发请求（1 字符全是噪声）；
//  2. **旧响应不得覆盖新响应**：每次发起前 abort 上一次，并用请求序号兜住「abort 晚于响应到达」
//     的竞态；
//  3. **无候选不弹面板**：不渲染空面板与「无结果」占位行——那会让光标附近突然出现一块空白。
//
// 另外：仅键入**不触发搜索**（PRD 明确不做输入即搜），结果区只由提交动作刷新。
import { TextInput } from "@mantine/core";
import { IconSearch } from "@tabler/icons-react";
import {
  useCallback,
  useEffect,
  useId,
  useImperativeHandle,
  type Ref,
  useRef,
  useState,
  type CSSProperties,
  type FocusEvent,
  type KeyboardEvent,
} from "react";
import { useTranslation } from "react-i18next";

import { suggestSearch, type SearchSuggestion } from "../../api/endpoints";

/** 防抖窗口：规格要求 ≤ 300ms，取 250ms 留出一帧余量。 */
export const SUGGEST_DEBOUNCE_MS = 250;

/** 发请求的最短输入长度（去空白后）：1 字符的候选全是噪声（规格 §3.9）。 */
export const SUGGEST_MIN_CHARS = 2;

/** 单次请求的候选上限：与后端夹取上限一致，避免两处口径漂移。 */
export const SUGGEST_LIMIT = 10;

export interface SearchSuggestInputProps {
  value: string;
  /** 输入变化（含候选确认后的回填）。 */
  onChange: (value: string) => void;
  /** 确认包名候选 / 直接回车：把最终表达式交给调用方发起搜索。 */
  onSearch: (value: string) => void;
  /** 确认仓库名候选：调用方写回 `repo:` 表达式，但**不**立即搜索。 */
  onPickRepository: (name: string) => void;
  dismissRef?: Ref<() => void>;
  placeholder: string;
  style?: CSSProperties;
}

export function SearchSuggestInput({
  value,
  onChange,
  onSearch,
  onPickRepository,
  placeholder,
  dismissRef,
  style,
}: SearchSuggestInputProps) {
  const { t } = useTranslation();
  const [items, setItems] = useState<SearchSuggestion[]>([]);
  const [open, setOpen] = useState(false);
  const [activeIndex, setActiveIndex] = useState(-1);
  // 组件根节点：判断「点击外部」时用，避免把面板内的点击当成外部而先关面板。
  const rootRef = useRef<HTMLDivElement | null>(null);
  // 在途请求的中止器与序号。序号是乱序保护的最后一道闸：即使某次响应在 abort 之后才落地
  // （例如适配层已把结果放进微任务队列），序号不匹配也不会写进状态。
  const controllerRef = useRef<AbortController | null>(null);
  const seqRef = useRef(0);
  const composing = useRef(false);
  const [draft, setDraft] = useState<string>();
  const listboxId = useId();
  const timer = useRef<number | undefined>(undefined);
  const typed = useRef<string | null>(null);
  // 关闭既撤销计时器也使已进入微任务队列的结果失效。只有下一次真实编辑才允许再次打开。
  const cancel = useCallback(() => {
    seqRef.current++;
    window.clearTimeout(timer.current);
    controllerRef.current?.abort();
    controllerRef.current = null;
    typed.current = null;
  }, []);
  const close = useCallback(() => {
    cancel();
    setItems([]);
    setOpen(false);
    setActiveIndex(-1);
  }, [cancel]);
  useImperativeHandle(dismissRef, () => close, [close]);
  useEffect(() => cancel, [cancel]);
  useEffect(() => {
    if (typed.current !== null && typed.current !== value) close();
  }, [value, close]);

  const edit = (next: string) => {
    close();
    onChange(next);
    const q = next.trim();
    if (q.length < SUGGEST_MIN_CHARS) return;
    typed.current = next;
    const seq = seqRef.current;
    timer.current = window.setTimeout(() => {
      if (seq !== seqRef.current) return;
      const controller = new AbortController();
      controllerRef.current = controller;
      void suggestSearch({ q, limit: SUGGEST_LIMIT, signal: controller.signal }).then(
        (result) => {
          if (seq !== seqRef.current) return;
          setItems(result.items);
          setOpen(result.items.length > 0);
        },
        () => {
          if (seq === seqRef.current) close();
        },
      );
    }, SUGGEST_DEBOUNCE_MS);
  };

  // 防抖期间还没有面板，点击工具条也必须撤销请求。保留鼠标与触屏事件兼容。
  useEffect(() => {
    const onOutside = (event: Event) => {
      if (typed.current !== null && !rootRef.current?.contains(event.target as Node)) close();
    };
    document.addEventListener("pointerdown", onOutside);
    document.addEventListener("mousedown", onOutside);
    return () => {
      document.removeEventListener("pointerdown", onOutside);
      document.removeEventListener("mousedown", onOutside);
    };
  }, [close]);

  const pick = (item: SearchSuggestion) => {
    close();
    if (item.type === "repository") {
      // 仓库名候选：写回 repo: 表达式但不搜索——用户可以继续追加关键词。
      onPickRepository(item.value);
      return;
    }
    // 包名候选：写入输入框并直接发起搜索（对齐既有 handleSubmit）。
    onChange(item.value);
    onSearch(item.value);
  };

  const handleKeyDown = (event: KeyboardEvent<HTMLInputElement>) => {
    if (composing.current || event.nativeEvent.isComposing || event.keyCode === 229) return;
    switch (event.key) {
      case "ArrowDown":
        if (items.length === 0) {
          return;
        }
        // 阻止光标跳到行尾：这里的方向键只服务于候选导航。
        event.preventDefault();
        setOpen(true);
        setActiveIndex((current) => (current + 1 >= items.length ? 0 : current + 1));
        return;
      case "ArrowUp":
        if (items.length === 0) {
          return;
        }
        event.preventDefault();
        setOpen(true);
        setActiveIndex((current) => (current <= 0 ? items.length - 1 : current - 1));
        return;
      case "Enter": {
        const picked = open && activeIndex >= 0 ? items[activeIndex] : undefined;
        if (picked) {
          event.preventDefault();
          pick(picked);
          return;
        }
        // 没有高亮项时回车就是「提交搜索」，与既有行为一致。
        close();
        onSearch(value);
        return;
      }
      case "Escape":
        if (open) event.preventDefault();
        close();
        return;
      default:
    }
  };

  const activeId = activeIndex >= 0 ? `${listboxId}-option-${activeIndex}` : undefined;

  useEffect(() => {
    if (open && activeId) document.getElementById(activeId)?.scrollIntoView?.({ block: "nearest" });
  }, [activeId, open]);
  // 焦点整体离开组件时收起面板（键盘 Tab 走开的主路径）。
  //
  // 只用 mousedown 判断「点击外部」是不够的：键盘用户按 Tab 离开不会产生 mousedown，
  // 面板会一直展开并盖住下方的筛选区，aria-expanded 也还停在 true。
  // 用 focusout（React 的 onBlur 即为冒泡版）配合 relatedTarget 判定：焦点仍在根节点内
  // （例如从输入框移到面板里的可聚焦元素）时不动；真正离开才关闭。
  // relatedTarget 为 null（焦点落到 document / 浏览器 UI）同样视为离开。
  // 鼠标点选候选的路径不受影响：面板项的 mousedown 已 preventDefault，焦点不会先离开。
  const handleBlur = (event: FocusEvent<HTMLDivElement>) => {
    if (!rootRef.current?.contains(event.relatedTarget as Node | null)) {
      close();
    }
  };

  return (
    <div ref={rootRef} style={{ position: "relative", ...style }} onBlur={handleBlur}>
      <TextInput
        placeholder={placeholder}
        // 可访问名称：只有 placeholder 时读屏软件不会把它当成一个具名输入框，
        // 且 placeholder 会随输入消失。统一用搜索框的既有文案键。
        aria-label={t("search.placeholder")}
        leftSection={<IconSearch size={16} />}
        value={draft ?? value}
        enterKeyHint="search"
        onCompositionStart={() => {
          composing.current = true;
          close();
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
        onKeyDown={handleKeyDown}
        // 组合框语义：展开态、候选列表与高亮项都要能被读屏软件跟随。
        role="combobox"
        aria-expanded={open}
        aria-controls={listboxId}
        aria-autocomplete="list"
        aria-activedescendant={activeId}
      />
      {open && items.length > 0 && (
        <div
          id={listboxId}
          role="listbox"
          aria-label={t("search.suggestLabel")}
          data-testid="search-suggest-listbox"
          style={{
            position: "absolute",
            top: "calc(100% + 4px)",
            left: 0,
            right: 0,
            zIndex: 300,
            background: "var(--mantine-color-body)",
            border: "1px solid var(--mantine-color-default-border)",
            borderRadius: 8,
            boxShadow: "var(--mantine-shadow-md)",
            maxHeight: 320,
            overflowY: "auto",
          }}
        >
          {items.map((item, index) => (
            <div
              key={`${item.type}:${item.value}`}
              id={`${listboxId}-option-${index}`}
              role="option"
              aria-selected={index === activeIndex}
              data-testid="search-suggest-option"
              data-type={item.type}
              data-value={item.value}
              // mousedown 时阻止默认行为：保住输入框焦点，避免 blur 先收起面板让点击落空。
              onMouseDown={(event) => {
                event.preventDefault();
                pick(item);
              }}
              onMouseEnter={() => setActiveIndex(index)}
              style={{
                display: "flex",
                alignItems: "center",
                gap: 8,
                padding: "6px 10px",
                cursor: "pointer",
                background:
                  index === activeIndex ? "var(--mantine-color-default-hover)" : "transparent",
              }}
            >
              <span style={{ flex: 1, minWidth: 0, overflow: "hidden", textOverflow: "ellipsis" }}>
                {item.value}
              </span>
              <span
                style={{
                  flexShrink: 0,
                  fontSize: 11,
                  color: "var(--mantine-color-dimmed)",
                }}
              >
                {item.type === "repository"
                  ? t("search.suggestTypeRepository")
                  : t("search.suggestTypePackage")}
              </span>
            </div>
          ))}
        </div>
      )}
    </div>
  );
}

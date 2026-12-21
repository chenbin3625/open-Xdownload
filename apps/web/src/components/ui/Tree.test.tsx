// @vitest-environment jsdom
import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { describe, expect, it, vi } from "vitest";
import { Tree, type TreeNode } from "../semi/Tree";

// 受控外壳：把 expandedKeys / selectedKey 的状态放在测试侧，
// 与真实调用点（LocalDirectoryPicker）的用法一致。
function Harness({
  initial,
  loadChildren,
  onLoadError,
}: {
  initial: TreeNode[];
  loadChildren?: (node: TreeNode) => Promise<void> | void;
  onLoadError?: (node: TreeNode, error: unknown) => void;
}) {
  const [nodes, setNodes] = useState(initial);
  const [expandedKeys, setExpandedKeys] = useState<string[]>([]);
  const [selectedKey, setSelectedKey] = useState<string>();

  return (
    <Tree
      nodes={nodes}
      expandedKeys={expandedKeys}
      selectedKey={selectedKey}
      onExpandedChange={setExpandedKeys}
      onSelect={(node) => setSelectedKey(node.key)}
      onLoadError={onLoadError}
      loadChildren={
        loadChildren &&
        (async (node) => {
          await loadChildren(node);
          setNodes((current) =>
            current.map((item) =>
              item.key === node.key
                ? { ...item, children: [{ key: `${node.key}/child`, title: "child", isLeaf: true }] }
                : item,
            ),
          );
        })
      }
    />
  );
}

const twoRoots: TreeNode[] = [
  { key: "a", title: "a" },
  { key: "b", title: "b", isLeaf: true },
];

describe("Tree", () => {
  it("只渲染展开路径上的节点", async () => {
    const user = userEvent.setup();
    render(
      <Harness
        initial={[
          { key: "a", title: "a", children: [{ key: "a/1", title: "a1", isLeaf: true }] },
        ]}
      />,
    );

    expect(screen.queryByText("a1")).toBeNull();
    await user.dblClick(screen.getByText("a"));
    expect(screen.getByText("a1")).not.toBeNull();
  });

  it("展开未加载的节点时触发懒加载", async () => {
    const user = userEvent.setup();
    const loadChildren = vi.fn(() => Promise.resolve());
    render(<Harness initial={twoRoots} loadChildren={loadChildren} />);

    await user.dblClick(screen.getByText("a"));
    expect(loadChildren).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(screen.getByText("child")).not.toBeNull());

    // 已加载过的节点再次展开不应重复请求
    await user.dblClick(screen.getByText("a"));
    await user.dblClick(screen.getByText("a"));
    expect(loadChildren).toHaveBeenCalledTimes(1);
  });

  it("keeps both siblings expanded when lazy loads finish out of order", async () => {
    const user = userEvent.setup();
    const resolve: Record<string, () => void> = {};
    render(<Harness initial={[{ key: "a", title: "a" }, { key: "b", title: "b" }]}
      loadChildren={node => new Promise<void>(done => { resolve[node.key] = done; })} />);
    await user.dblClick(screen.getByText("a"));
    await user.dblClick(screen.getByText("b"));
    await act(async () => resolve.b());
    await waitFor(() => expect(screen.getAllByText("child")).toHaveLength(1));
    await act(async () => resolve.a());
    await waitFor(() => expect(screen.getAllByText("child")).toHaveLength(2));
  });

  it("叶子节点不暴露 aria-expanded", () => {
    render(<Harness initial={twoRoots} loadChildren={() => {}} />);
    const items = screen.getAllByRole("treeitem");
    expect(items[0].getAttribute("aria-expanded")).toBe("false");
    expect(items[1].hasAttribute("aria-expanded")).toBe(false);
  });

  it("方向键移动焦点，右键展开、左键收起", async () => {
    const user = userEvent.setup();
    render(
      <Harness
        initial={[
          { key: "a", title: "a", children: [{ key: "a/1", title: "a1", isLeaf: true }] },
          { key: "b", title: "b", isLeaf: true },
        ]}
      />,
    );

    const items = screen.getAllByRole("treeitem");
    // roving tabindex：只有激活项可 Tab 到达
    expect(items[0].getAttribute("tabindex")).toBe("0");
    expect(items[1].getAttribute("tabindex")).toBe("-1");

    items[0].focus();
    await user.keyboard("{ArrowRight}");
    expect(screen.getByText("a1")).not.toBeNull();

    await user.keyboard("{ArrowLeft}");
    expect(screen.queryByText("a1")).toBeNull();

    await user.keyboard("{ArrowDown}");
    expect(document.activeElement?.getAttribute("data-key")).toBe("b");
  });

  it("懒加载失败时回调 onLoadError，不产生未处理 rejection", async () => {
    const user = userEvent.setup();
    const failure = new Error("network down");
    const loadChildren = vi.fn(() => Promise.reject(failure));
    const onLoadError = vi.fn();
    render(<Harness initial={twoRoots} loadChildren={loadChildren} onLoadError={onLoadError} />);

    await user.dblClick(screen.getByText("a"));

    await waitFor(() => expect(onLoadError).toHaveBeenCalledTimes(1));
    expect(onLoadError).toHaveBeenCalledWith(
      expect.objectContaining({ key: "a" }),
      failure,
    );
    // 失败后 loading 状态要清掉，箭头恢复可点（不能一直转圈）
    await waitFor(() => expect(screen.queryByRole("img")).toBeNull());
    expect(screen.getByText("a")).not.toBeNull();
  });

  it("Enter 选中并同步 aria-selected", async () => {
    const user = userEvent.setup();
    render(<Harness initial={twoRoots} />);

    screen.getAllByRole("treeitem")[0].focus();
    await user.keyboard("{Enter}");
    expect(screen.getAllByRole("treeitem")[0].getAttribute("aria-selected")).toBe("true");
  });

  it("treats implicit leaves (children: []) as non-expandable leaves", async () => {
    const user = userEvent.setup();
    render(<Harness initial={[{ key: "empty", title: "empty", children: [] }]} />);
    const item = screen.getByRole("treeitem");
    expect(item.hasAttribute("aria-expanded")).toBe(false);
    item.focus();
    await user.keyboard("{ArrowRight}");
    expect(item.hasAttribute("aria-expanded")).toBe(false);
  });

  it("deduplicates concurrent loadChildren calls and does not expand on rejection", async () => {
    const user = userEvent.setup();
    let rejectLoad!: (err: Error) => void;
    const loadChildren = vi.fn(() => new Promise<void>((_, reject) => { rejectLoad = reject; }));
    const onLoadError = vi.fn();
    render(<Harness initial={[{ key: "a", title: "a" }]} loadChildren={loadChildren} onLoadError={onLoadError} />);
    const item = screen.getByRole("treeitem");
    item.focus();
    await user.keyboard("{ArrowRight}");
    await user.keyboard("{ArrowRight}");
    expect(loadChildren).toHaveBeenCalledTimes(1);
    await act(async () => rejectLoad(new Error("boom")));
    await waitFor(() => expect(onLoadError).toHaveBeenCalledTimes(1));
    expect(item.getAttribute("aria-expanded")).toBe("false");
  });

  it("prunes empty lazy-loaded directories from expandedKeys and lets ArrowLeft jump to parent", async () => {
    const user = userEvent.setup();
    let currentExpanded: string[] = ["root"];
    let markEmpty!: () => void;

    function EmptyDirHarness() {
      const [nodes, setNodes] = useState<TreeNode[]>([
        { key: "root", title: "root", children: [{ key: "root/empty", title: "empty" }] },
      ]);
      const [expandedKeys, setExpandedKeys] = useState<string[]>(["root"]);
      const [selectedKey, setSelectedKey] = useState<string>();
      currentExpanded = expandedKeys;
      markEmpty = () => {
        setNodes((current) =>
          current.map((item) =>
            item.key === "root"
              ? {
                  ...item,
                  children: item.children?.map((child) =>
                    child.key === "root/empty" ? { ...child, children: [] } : child,
                  ),
                }
              : item,
          ),
        );
      };

      return (
        <Tree
          nodes={nodes}
          expandedKeys={expandedKeys}
          selectedKey={selectedKey}
          onExpandedChange={setExpandedKeys}
          onSelect={(node) => setSelectedKey(node.key)}
          loadChildren={async () => {
            // Simulate loadChildren resolving before React commits the empty children update
            queueMicrotask(markEmpty);
          }}
        />
      );
    }

    render(<EmptyDirHarness />);
    const emptyItem = screen.getAllByRole("treeitem")[1]!;
    expect(emptyItem.getAttribute("data-key")).toBe("root/empty");

    emptyItem.focus();
    await user.keyboard("{ArrowRight}");

    await waitFor(() => {
      const updatedEmpty = screen.getAllByRole("treeitem")[1]!;
      expect(updatedEmpty.hasAttribute("aria-expanded")).toBe(false);
      expect(currentExpanded).toEqual(["root"]);
    });

    const updatedEmpty = screen.getAllByRole("treeitem")[1]!;
    updatedEmpty.focus();
    await user.keyboard("{ArrowLeft}");
    expect(document.activeElement?.getAttribute("data-key")).toBe("root");
  });
});

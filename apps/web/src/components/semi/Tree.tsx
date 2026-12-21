import "@douyinfe/semi-ui/react19-adapter";
import React, { useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import Spin from "@douyinfe/semi-ui/lib/es/spin";
import STree from "@douyinfe/semi-ui/lib/es/tree";
import { cn } from "../../lib/cn";
import { t, useTranslation } from "../../lib/i18n";

export interface TreeNode {
  key: string;
  title: React.ReactNode;
  isLeaf?: boolean;
  children?: TreeNode[];
}

export function Tree({ nodes, expandedKeys, selectedKey, onExpandedChange, onSelect, loadChildren, onLoadError, className }: {
  nodes: TreeNode[];
  expandedKeys: string[];
  selectedKey?: string;
  onExpandedChange: (keys: string[]) => void;
  onSelect: (node: TreeNode) => void;
  loadChildren?: (node: TreeNode) => void | Promise<void>;
  onLoadError?: (node: TreeNode, e: unknown) => void;
  className?: string;
}) {
  const { i18n } = useTranslation();
  const root = useRef<HTMLDivElement>(null);
  const [focused, setFocused] = useState<string>();
  const expanded = useRef(expandedKeys);
  expanded.current = expandedKeys;
  const [loading, setLoading] = useState<string[]>([]);
  const loadingKeysRef = useRef<Set<string>>(new Set());

  const hasLoadChildren = Boolean(loadChildren);
  const mountedRef = useRef(true);
  const latestNodesRef = useRef(nodes);
  latestNodesRef.current = nodes;
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const { normalizedNodes, visible, visibleByKey, parents, expandedSet, leafKeys, effectiveExpandedKeys } = useMemo(() => {
    const nextLeafKeys = new Set<string>();
    function treeData(items: TreeNode[]): TreeNode[] {
      return items.map(node => {
        const isLeaf = node.isLeaf ?? (node.children ? node.children.length === 0 : !hasLoadChildren);
        if (isLeaf) nextLeafKeys.add(node.key);
        return {
          ...node,
          isLeaf,
          children: node.children ? treeData(node.children) : undefined,
        };
      });
    }

    const nextNormalized = treeData(nodes);
    const nextEffectiveExpandedKeys = expandedKeys.filter(key => !nextLeafKeys.has(key));
    const nextExpandedSet = new Set(nextEffectiveExpandedKeys);
    const nextVisible: TreeNode[] = [];
    const nextVisibleByKey = new Map<string, TreeNode>();
    const nextParents = new Map<string, string>();

    function visit(items: TreeNode[], parent?: string) {
      for (const item of items) {
        nextVisible.push(item);
        nextVisibleByKey.set(item.key, item);
        if (parent) nextParents.set(item.key, parent);
        if (nextExpandedSet.has(item.key)) visit(item.children ?? [], item.key);
      }
    }
    visit(nextNormalized);

    return {
      normalizedNodes: nextNormalized,
      visible: nextVisible,
      visibleByKey: nextVisibleByKey,
      parents: nextParents,
      expandedSet: nextExpandedSet,
      leafKeys: nextLeafKeys,
      effectiveExpandedKeys: nextEffectiveExpandedKeys,
    };
  }, [nodes, expandedKeys, hasLoadChildren]);

  const onExpandedChangeRef = useRef(onExpandedChange);
  onExpandedChangeRef.current = onExpandedChange;
  useEffect(() => {
    if (effectiveExpandedKeys.length !== expandedKeys.length) {
      expanded.current = effectiveExpandedKeys;
      onExpandedChangeRef.current(effectiveExpandedKeys);
    }
  }, [effectiveExpandedKeys, expandedKeys.length, leafKeys]);

  const activeKey = focused && visibleByKey.has(focused) ? focused : visible[0]?.key;

  useLayoutEffect(() => {
    const container = root.current;
    if (!container) return;
    container.querySelector('[role="tree"]')?.setAttribute("aria-label", t("目录树"));
    for (const item of container.querySelectorAll<HTMLElement>('[role="treeitem"]')) {
      const key = item.dataset.key;
      const node = key !== undefined ? visibleByKey.get(key) : undefined;
      item.tabIndex = node && node.key === activeKey ? 0 : -1;
      if (node?.isLeaf) item.removeAttribute("aria-expanded");
    }
  }, [visibleByKey, activeKey, selectedKey, loading, i18n.resolvedLanguage]);

  function findNode(items: TreeNode[], key: string): TreeNode | undefined {
    for (const item of items) {
      if (item.key === key) return item;
      if (item.children) {
        const found = findNode(item.children, key);
        if (found) return found;
      }
    }
    return undefined;
  }

  async function expand(node: TreeNode, open: boolean) {
    if (open && node.isLeaf) return;
    if (open && loadChildren && !node.children && !node.isLeaf) {
      if (loadingKeysRef.current.has(node.key)) return;
      loadingKeysRef.current.add(node.key);
      setLoading(current => current.includes(node.key) ? current : [...current, node.key]);
      try {
        await loadChildren(node);
      } catch (error) {
        onLoadError?.(node, error);
        return;
      } finally {
        loadingKeysRef.current.delete(node.key);
        if (mountedRef.current) {
          setLoading(current => current.filter(key => key !== node.key));
        }
      }
      if (!mountedRef.current) return;
      const latest = findNode(latestNodesRef.current, node.key);
      if (latest && (latest.isLeaf || (latest.children && latest.children.length === 0))) return;
    }
    expanded.current = open ? [...new Set([...expanded.current, node.key])] : expanded.current.filter(key => key !== node.key);
    onExpandedChange(expanded.current);
  }

  return <div ref={root} onFocus={e => {
    const item = (e.target as HTMLElement).closest<HTMLElement>('[role="treeitem"]');
    if (item) setFocused(item.dataset.key);
  }} onKeyDown={e => {
    if (e.altKey || e.ctrlKey || e.metaKey) return;
    const item = (e.target as HTMLElement).closest<HTMLElement>('[role="treeitem"]');
    const index = visible.findIndex(node => node.key === item?.dataset.key);
    if (index < 0) return;
    const node = visible[index];
    let next: string | undefined;
    if (e.key === "ArrowDown") next = visible[Math.min(index + 1, visible.length - 1)]?.key;
    else if (e.key === "ArrowUp") next = visible[Math.max(index - 1, 0)]?.key;
    else if (e.key === "Home") next = visible[0]?.key;
    else if (e.key === "End") next = visible.at(-1)?.key;
    else if (e.key === "ArrowRight" && !node.isLeaf) {
      if (expandedSet.has(node.key)) next = node.children?.[0]?.key;
      else void expand(node, true);
    } else if (e.key === "ArrowLeft") {
      if (!node.isLeaf && expandedSet.has(node.key)) void expand(node, false);
      else next = parents.get(node.key);
    } else if (e.key === "Enter" || e.key === " ") onSelect(node);
    else return;
    e.preventDefault();
    e.stopPropagation();
    if (next) {
      setFocused(next);
      Array.from(root.current?.querySelectorAll<HTMLElement>('[role="treeitem"]') ?? []).find(item => item.dataset.key === next)?.focus();
    }
  }}>
    <STree
      treeData={normalizedNodes}
      keyMaps={{ label: "title", value: "key" }}
      loadData={loadChildren ? async () => {} : undefined}
      expandAction="doubleClick"
      expandedKeys={effectiveExpandedKeys}
      value={selectedKey}
      onExpand={(_keys, data) => {
        const node = data.node as TreeNode;
        void expand(node, data.expanded === true);
      }}
      onSelect={(_keys, _selected, node) => onSelect(node as TreeNode)}
      renderLabel={(label, node) => <span>{label}{loading.includes(String(node?.key)) && <Spin size="small" />}</span>}
      className={cn(className)}
      motion={false}
    />
  </div>;
}

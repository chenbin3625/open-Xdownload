// @vitest-environment jsdom
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import React from "react";
import { describe, expect, it, vi } from "vitest";
import { CountBadge, Pagination, buildPageItems } from "../semi";

describe("buildPageItems", () => {
  it("总页数不超过 7 时全部列出，不折叠", () => {
    expect(buildPageItems(1, 7)).toEqual([1, 2, 3, 4, 5, 6, 7]);
  });

  it("当前页在中间时两侧各折叠一次", () => {
    expect(buildPageItems(10, 20)).toEqual([1, "gap", 9, 10, 11, "gap", 20]);
  });

  it("当前页贴近首页时只在右侧折叠", () => {
    expect(buildPageItems(2, 20)).toEqual([1, 2, 3, "gap", 20]);
  });

  it("当前页贴近末页时只在左侧折叠", () => {
    expect(buildPageItems(19, 20)).toEqual([1, "gap", 18, 19, 20]);
  });

  it("相邻页码之间不插入无意义的省略号", () => {
    // 4 与 1 之间只差 2，展开成 2/3 更自然，但至少不能出现代表单页的 gap
    expect(buildPageItems(3, 20)).toEqual([1, 2, 3, 4, "gap", 20]);
  });
});

describe("Pagination", () => {
  it("首页禁用上一页，末页禁用下一页", () => {
    const { unmount } = render(
      <Pagination page={1} pageSize={10} total={100} onPageChange={() => {}} />,
    );
    const previous = screen.getByRole("button", { name: "上一页" });
    const next = screen.getByRole("button", { name: "下一页" });
    expect(previous.getAttribute("aria-disabled")).toBe("true");
    expect(previous.getAttribute("title")).toBe("上一页");
    expect(next.getAttribute("aria-disabled")).toBe("false");
    expect(next.getAttribute("title")).toBe("下一页");
    unmount();

    render(<Pagination page={10} pageSize={10} total={100} onPageChange={() => {}} />);
    expect(screen.getByRole("button", { name: "下一页" }).getAttribute("aria-disabled")).toBe("true");
  });

  it("当前页用 aria-current 标记", async () => {
    render(<Pagination page={3} pageSize={10} total={100} onPageChange={() => {}} />);
    expect((await screen.findByRole("button", { name: "第 3 页" })).getAttribute("aria-current")).toBe("page");
  });

  it("点击页码回传目标页", async () => {
    const user = userEvent.setup();
    const onPageChange = vi.fn();
    render(<Pagination page={1} pageSize={10} total={100} onPageChange={onPageChange} />);

    await user.click(await screen.findByRole("button", { name: "第 2 页" }));
    expect(onPageChange).toHaveBeenCalledWith(2);

    await user.click(screen.getByRole("button", { name: "下一页" }));
    expect(onPageChange).toHaveBeenLastCalledWith(2);
  });

  it("page 超出范围时收敛到最后一页，不会渲染越界页码", async () => {
    // 后端 total 变小而前端 page 还停在旧值时不能崩
    render(<Pagination page={99} pageSize={10} total={30} onPageChange={() => {}} />);
    expect((await screen.findByRole("button", { name: "第 3 页" })).getAttribute("aria-current")).toBe("page");
    expect(screen.queryByRole("button", { name: "第 4 页" })).toBeNull();
  });

  it("total 为 0 时仍渲染第 1 页且两侧翻页均禁用", async () => {
    render(<Pagination page={1} pageSize={10} total={0} onPageChange={() => {}} />);
    expect(await screen.findByRole("button", { name: "第 1 页" })).not.toBeNull();
    expect(screen.getByRole("button", { name: "上一页" }).getAttribute("aria-disabled")).toBe("true");
    expect(screen.getByRole("button", { name: "下一页" }).getAttribute("aria-disabled")).toBe("true");
  });

  it("未传 onPageSizeChange 时不渲染每页条数选择器", () => {
    render(<Pagination page={1} pageSize={10} total={100} onPageChange={() => {}} />);
    expect(screen.queryByRole("combobox", { name: "每页条数" })).toBeNull();
  });

  it("pageSize 为 0 时不渲染 Infinity 页码", async () => {
    // 除零会让 Math.ceil(total / 0) = Infinity，页码里会出现 "Infinity"
    render(<Pagination page={1} pageSize={0} total={100} onPageChange={() => {}} />);
    expect(screen.queryByText("Infinity")).toBeNull();
    expect(await screen.findByRole("button", { name: "第 1 页" })).not.toBeNull();
  });

  it("total 为负或 page 非有限值时收敛到第 1 页", async () => {
    const { unmount } = render(
      <Pagination page={1} pageSize={10} total={-5} onPageChange={() => {}} />,
    );
    expect(screen.getByText("共 0 条")).not.toBeNull();
    expect(await screen.findByRole("button", { name: "第 1 页" })).not.toBeNull();
    unmount();

    render(<Pagination page={Number.NaN} pageSize={10} total={30} onPageChange={() => {}} />);
    expect(screen.queryByText("NaN")).toBeNull();
    expect(await screen.findByRole("button", { name: "第 1 页" })).not.toBeNull();
  });

  it("当前页码使用 Semi 的激活态", async () => {
    render(<Pagination page={2} pageSize={10} total={100} onPageChange={() => {}} />);
    const current = await screen.findByRole("button", { name: "第 2 页" });
    expect(current.className).toContain("semi-page-item-active");
    expect(current.className).not.toContain("text-white");
  });

  it("totalLabel 自定义总数文案", () => {
    render(
      <Pagination
        page={1}
        pageSize={10}
        total={42}
        onPageChange={() => {}}
        totalLabel={(total) => `共 ${total} 个任务`}
      />,
    );
    expect(screen.getByText("共 42 个任务")).not.toBeNull();
  });

  it("totalLabel 返回 undefined 时隐藏总数文案而不回退默认文案", () => {
    render(
      <Pagination
        page={1}
        pageSize={10}
        total={42}
        onPageChange={() => {}}
        totalLabel={() => undefined}
      />,
    );
    expect(screen.queryByText("共 42 条")).toBeNull();
  });
});

describe("CountBadge", () => {
  it("maps tone to Semi badge type and hides non-positive count", () => {
    const { container, rerender } = render(<CountBadge count={0} tone="danger" />);
    expect(container.firstChild).toBeNull();
    rerender(<CountBadge count={5} tone="danger" />);
    expect(container.querySelector(".semi-badge-danger")).not.toBeNull();
    expect(screen.getByText("5")).not.toBeNull();
  });
});

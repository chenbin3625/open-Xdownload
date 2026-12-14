// @vitest-environment jsdom
import { renderWithProviders as render, screen } from "../../test/render";
import userEvent from "@testing-library/user-event";
import React from "react";
import { describe, expect, it, vi } from "vitest";
import { AppSidebar, type AppSidebarProps } from "./AppSidebar";

const baseProps: AppSidebarProps = {
  activeSection: "tasks",
  onSectionChange: () => {},
};

describe("AppSidebar", () => {
  it("使用更窄的侧边栏宽度", () => {
    const { container } = render(<AppSidebar {...baseProps} />);

    expect(container.querySelector("aside")?.className).toContain("lg:w-50");
  });

  it("品牌区不展示版本号", () => {
    render(<AppSidebar {...baseProps} />);

    expect(screen.getByText("open-Xdownload")).not.toBeNull();
    expect(screen.queryByText(`v${__APP_VERSION__}`)).toBeNull();
  });

  it("用 aria-current 标记当前导航项", () => {
    render(<AppSidebar {...baseProps} activeSection="gallery" />);

    expect(screen.getByRole("menuitem", { name: /媒体归档/ }).getAttribute("aria-current")).toBe(
      "page",
    );
    expect(
      screen.getByRole("menuitem", { name: /任务中心/ }).hasAttribute("aria-current"),
    ).toBe(false);
  });

  it("分组可独立折叠，只有点击页面才触发导航", async () => {
    const user = userEvent.setup();
    const onSectionChange = vi.fn();
    render(<AppSidebar {...baseProps} onSectionChange={onSectionChange} activeSection="gallery" />);

    const tasks = screen.getByRole("menuitem", { name: "任务管理", expanded: true });
    const media = screen.getByRole("menuitem", { name: "媒体浏览", expanded: true });
    await user.click(media);
    expect(media.getAttribute("aria-expanded")).toBe("false");
    expect(tasks.getAttribute("aria-expanded")).toBe("true");
    expect(screen.getByRole("menuitem", { name: "任务中心" })).not.toBeNull();
    expect(screen.getByRole("menuitem", { name: "归档计划" })).not.toBeNull();
    await user.click(media);
    expect(onSectionChange).not.toHaveBeenCalled();
    expect(screen.getByRole("menuitem", { name: "媒体归档", current: "page" })).not.toBeNull();
    await user.click(screen.getByRole("menuitem", { name: "推文归档" }));
    expect(onSectionChange).toHaveBeenCalledWith("tweets");
  });

  it("overview / workbench / tasks 都落在任务调度中心一项上", () => {
    for (const section of ["overview", "workbench", "tasks"] as const) {
      const { unmount } = render(<AppSidebar {...baseProps} activeSection={section} />);
      expect(
        screen.getByRole("menuitem", { name: /任务中心/ }).getAttribute("aria-current"),
      ).toBe("page");
      unmount();
    }
  });

  it("点击导航项回传 section key", async () => {
    const user = userEvent.setup();
    const onSectionChange = vi.fn();
    render(<AppSidebar {...baseProps} onSectionChange={onSectionChange} />);

    await user.click(screen.getByRole("menuitem", { name: /系统配置/ }));
    expect(onSectionChange).toHaveBeenCalledWith("settings");
  });

  it("菜单项只展示统一字数的名称，不展示数量徽标", () => {
    render(<AppSidebar {...baseProps} />);

    for (const label of ["任务中心", "归档计划", "媒体归档", "系统配置"]) {
      expect(label.length).toBe(4);
      expect(screen.getByRole("menuitem", { name: label })).not.toBeNull();
    }
    expect(screen.queryByText("3 运行")).toBeNull();
    expect(screen.queryByText("12")).toBeNull();
    expect(screen.queryByText("7")).toBeNull();
    expect(screen.queryByText("5")).toBeNull();
  });

  it("不在侧边栏展示新建下载按钮", () => {
    render(<AppSidebar {...baseProps} />);

    expect(screen.queryByRole("button", { name: /新建任务|新建下载/ })).toBeNull();
  });

  it("侧边菜单不再展示失败队列入口", () => {
    render(<AppSidebar {...baseProps} />);
    expect(screen.queryByText("失败推文队列")).toBeNull();
    expect(screen.queryByText("失败队列")).toBeNull();
    expect(screen.queryByRole("button", { name: "处理失败" })).toBeNull();
  });
});

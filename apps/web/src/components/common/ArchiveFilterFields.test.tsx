// @vitest-environment jsdom
import { fireEvent, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { describe, expect, it } from "vitest";
import type { ArchiveFilter } from "../../lib/api";
import { ArchiveFilterFields } from "./ArchiveFilterFields";

describe("ArchiveFilterFields", () => {
  it("keeps local MiB draft while focused so typing 0.5 does not wipe 0", async () => {
    const user = userEvent.setup();
    function Harness() {
      const [filter, setFilter] = useState<ArchiveFilter | null>(null);
      return (
        <>
          <ArchiveFilterFields value={filter} onChange={setFilter} />
          <output data-testid="min-bytes">{filter?.minBytes ?? ""}</output>
          <button type="button">blur</button>
        </>
      );
    }

    render(<Harness />);
    const input = screen.getByLabelText("最小文件体积 (MiB)") as HTMLInputElement;
    await user.click(input);
    await user.type(input, "0.5");

    expect(input.value).toBe("0.5");
    expect(screen.getByTestId("min-bytes").textContent).toBe(String(Math.round(0.5 * 1048576)));

    await user.click(screen.getByRole("button", { name: "blur" }));
    expect(input.value).toBe("0.5");
  });

  it("links min and max bounds between sinceDate and untilDate inputs", () => {
    function Harness() {
      const [filter, setFilter] = useState<ArchiveFilter | null>({
        sinceDate: "2026-01-10",
        untilDate: "2026-02-20",
      });
      return <ArchiveFilterFields value={filter} onChange={setFilter} />;
    }

    render(<Harness />);
    const sinceInput = screen.getByLabelText("发布开始日期") as HTMLInputElement;
    const untilInput = screen.getByLabelText("发布结束日期") as HTMLInputElement;

    expect(sinceInput.max).toBe("2026-02-20");
    expect(untilInput.min).toBe("2026-01-10");

    fireEvent.change(untilInput, { target: { value: "" } });
    expect(sinceInput.max).toBe("");
  });
});

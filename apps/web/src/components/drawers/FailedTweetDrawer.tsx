import { t, useTranslation } from "../../lib/i18n";
import { AlertCircle } from "lucide-react";
import React from "react";
import { Drawer } from "../semi/overlays";
import { Tag } from "../semi/data";
import { FailedTweetQueue } from "../jobs/FailedTweetQueue";

export interface FailedTweetDrawerProps {
  open: boolean;
  onClose: () => void;
  total: number;
}

export const FailedTweetDrawer = React.memo(function FailedTweetDrawer({
  open,
  onClose,
  total,
}: FailedTweetDrawerProps) {
  useTranslation();
  return (
    <Drawer
      open={open}
      onClose={onClose}
      width="44rem"
      className="failed-tweet-drawer"
      title={
        <div className="failed-drawer-title">
          <span className="failed-drawer-icon" aria-hidden="true">
            <AlertCircle className="size-4" />
          </span>
          <span className="font-semibold text-fg">{t("失败推文队列")}</span>
          <Tag tone="danger" size="sm" className="tabular-nums">
            {total}
          </Tag>
        </div>
      }
    >
      <div className="failed-tweet-drawer-body">
        <FailedTweetQueue total={total} />
      </div>
    </Drawer>
  );
});

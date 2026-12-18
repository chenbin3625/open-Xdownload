import React from "react";
import Button, { type ButtonProps } from "@douyinfe/semi-ui/lib/es/button";
import { Tooltip } from "./overlays";

export interface IconButtonProps extends Omit<ButtonProps, "children"> {
  "aria-label": string;
  tooltip?: React.ReactNode;
}

export const IconButton = React.forwardRef<React.ComponentRef<typeof Button>, IconButtonProps>(
  function IconButton({ tooltip, "aria-label": ariaLabel, ...props }, ref) {
    return (
      <Tooltip content={tooltip ?? ariaLabel}>
        <Button ref={ref} {...props} aria-label={ariaLabel} />
      </Tooltip>
    );
  },
);

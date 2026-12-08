// SPDX-License-Identifier: AGPL-3.0-only

import { cva, type VariantProps } from "class-variance-authority";
import { Slot } from "radix-ui";
import type { ButtonHTMLAttributes, ReactNode, Ref } from "react";

import { cn } from "./cn";
import { Spinner } from "./feedback";

const button = cva(
  "inline-flex shrink-0 select-none items-center justify-center gap-2 whitespace-nowrap rounded-md font-medium " +
    "transition-[background-color,border-color,color,box-shadow,transform] duration-150 ease-out " +
    "active:translate-y-px disabled:pointer-events-none disabled:opacity-50 [&_svg]:size-4 [&_svg]:shrink-0",
  {
    variants: {
      variant: {
        primary: "bg-accent text-accent-fg shadow-xs hover:bg-accent-hover",
        secondary: "border border-border-strong bg-surface text-fg shadow-xs hover:bg-hover",
        ghost: "text-fg hover:bg-hover active:bg-pressed",
        danger: "bg-crit-solid text-white shadow-xs hover:brightness-95",
        "danger-outline": "border border-crit/40 bg-surface text-crit-text hover:bg-crit-soft",
        link: "h-auto rounded-xs px-0 text-accent-text underline-offset-4 hover:underline",
      },
      size: {
        sm: "h-8 px-3 text-[13px]",
        md: "h-9 px-3.5 text-sm",
        lg: "h-11 px-5 text-[15px]",
        icon: "size-9",
        "icon-sm": "size-8",
      },
    },
    defaultVariants: { variant: "secondary", size: "md" },
  },
);

export interface ButtonProps extends ButtonHTMLAttributes<HTMLButtonElement>, VariantProps<typeof button> {
  /** Shows a spinner and blocks clicks; the label stays visible so the width does not jump. */
  loading?: boolean;
  /** Render the child element (for example a router link) with the button look. */
  asChild?: boolean;
  ref?: Ref<HTMLButtonElement>;
  children?: ReactNode;
}

export function Button({ className, variant, size, loading, asChild, disabled, children, ref, ...props }: ButtonProps) {
  const Comp = asChild ? Slot.Root : "button";
  return (
    <Comp
      ref={ref}
      className={cn(button({ variant, size }), className)}
      disabled={disabled || loading}
      aria-busy={loading || undefined}
      {...(asChild ? {} : { type: props.type ?? "button" })}
      {...props}
    >
      {asChild ? (
        children
      ) : (
        <>
          {loading && <Spinner className="size-4" />}
          {children}
        </>
      )}
    </Comp>
  );
}

export interface IconButtonProps extends Omit<ButtonProps, "children" | "aria-label"> {
  /** Accessible name; also what the tooltip of the caller should say. */
  label: string;
  children: ReactNode;
}

/** A square button holding only an icon. The label is mandatory because there is no visible text. */
export function IconButton({ label, size = "icon", variant = "ghost", children, ...props }: IconButtonProps) {
  return (
    <Button aria-label={label} size={size} variant={variant} {...props}>
      {children}
    </Button>
  );
}

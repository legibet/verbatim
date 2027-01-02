import * as React from "react"
import { cn } from "@/lib/utils"

// Dense data table: hairline row rules, sticky header, numbers right-aligned
// by the caller (className="num text-right").

function Table({ className, ...props }: React.ComponentProps<"table">) {
  return <table data-slot="table" className={cn("w-full border-separate border-spacing-0 text-[13px]", className)} {...props} />
}

function DetailTable({ className, ...props }: React.ComponentProps<"table">) {
  return (
    <div className="overflow-x-auto rounded-md border bg-background">
      <table
        className={cn(
          "w-full border-separate border-spacing-0 text-[12.5px] [&_td]:h-8 [&_td]:border-t [&_td]:border-rule [&_td]:px-3 [&_th]:h-8 [&_th]:bg-surface [&_th]:px-3 [&_th]:text-xs [&_th]:font-medium [&_th]:whitespace-nowrap [&_th]:text-muted-foreground",
          className,
        )}
        {...props}
      />
    </div>
  )
}

function TableHeader({ className, ...props }: React.ComponentProps<"thead">) {
  return <thead data-slot="table-header" className={cn("sticky top-0 z-10", className)} {...props} />
}

function TableBody({ className, ...props }: React.ComponentProps<"tbody">) {
  return <tbody data-slot="table-body" className={cn("last:[&>tr:last-child>td]:border-b-0", className)} {...props} />
}

function TableFooter({ className, ...props }: React.ComponentProps<"tfoot">) {
  return <tfoot data-slot="table-footer" className={cn("bg-surface font-medium [&_td]:border-t [&_td]:border-b-0 [&_td]:border-border", className)} {...props} />
}

function TableRow({ className, ...props }: React.ComponentProps<"tr">) {
  return (
    <tr
      data-slot="table-row"
      className={cn("hover:bg-surface data-[state=selected]:bg-muted", className)}
      {...props}
    />
  )
}

function TableHead({ className, ...props }: React.ComponentProps<"th">) {
  return (
    <th
      data-slot="table-head"
      className={cn(
        "h-9 border-b border-border bg-surface px-2 text-left align-middle text-xs font-medium whitespace-nowrap text-muted-foreground first:pl-4 last:pr-4",
        className
      )}
      {...props}
    />
  )
}

function TableCell({ className, ...props }: React.ComponentProps<"td">) {
  return (
    <td
      data-slot="table-cell"
      className={cn("h-10 border-b border-rule px-2 py-2 align-middle leading-5 whitespace-nowrap first:pl-4 last:pr-4", className)}
      {...props}
    />
  )
}

export { DetailTable, Table, TableHeader, TableBody, TableFooter, TableHead, TableRow, TableCell }

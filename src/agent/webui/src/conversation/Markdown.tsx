import { Fragment, createElement, useMemo } from "react";
import {
  parseMarkdown,
  type MarkdownBlock,
  type MarkdownInline,
} from "./markdown";
import { sharedURL } from "./presentation";
import { SharedLink } from "../files/SharedLink";

function Inline({ nodes }: { nodes: MarkdownInline[] }) {
  return nodes.map((node, index) => {
    if (node.type === "text")
      return <Fragment key={index}>{node.text}</Fragment>;
    if (node.type === "break") return <br key={index} />;
    if (node.type === "code") return <code key={index}>{node.text}</code>;
    if (node.type === "link") {
      const shared = sharedURL(node.href);
      const external = /^https?:/i.test(node.href) || Boolean(shared);
      if (shared && !shared.endsWith("/"))
        return (
          <SharedLink
            key={index}
            href={shared}
            target="_blank"
            rel="noopener noreferrer"
          >
            <Inline nodes={node.children} />
          </SharedLink>
        );
      return (
        <a
          key={index}
          href={shared || node.href}
          className={
            shared && !shared.endsWith("/") ? "shared-file-link" : undefined
          }
          target={external ? "_blank" : undefined}
          rel={external ? "noopener noreferrer" : undefined}
        >
          <Inline nodes={node.children} />
        </a>
      );
    }
    if ("children" in node)
      return createElement(
        node.type,
        { key: index },
        <Inline nodes={node.children} />,
      );
    return null;
  });
}

function Blocks({ blocks }: { blocks: MarkdownBlock[] }) {
  return blocks.map((block, index) => {
    switch (block.type) {
      case "heading":
        return createElement(
          `h${block.level}`,
          { key: index },
          <Inline nodes={block.inline} />,
        );
      case "code":
        return (
          <pre key={index} data-lang={block.lang || undefined}>
            <code>{block.text}</code>
          </pre>
        );
      case "rule":
        return <hr key={index} />;
      case "quote":
        return (
          <blockquote key={index}>
            <Blocks blocks={block.blocks} />
          </blockquote>
        );
      case "list": {
        const children = block.items.map((item, at) => (
          <li key={at}>
            {item.length === 1 && item[0].type === "paragraph" ? (
              <Inline nodes={item[0].inline} />
            ) : (
              <Blocks blocks={item} />
            )}
          </li>
        ));
        return block.ordered ? (
          <ol key={index} start={block.start}>
            {children}
          </ol>
        ) : (
          <ul key={index}>{children}</ul>
        );
      }
      case "table":
        return (
          <div key={index} className="md-table">
            <table>
              <thead>
                <tr>
                  {block.header.map((cell, column) => (
                    <th
                      key={column}
                      style={{ textAlign: block.align[column] || undefined }}
                    >
                      <Inline nodes={cell} />
                    </th>
                  ))}
                </tr>
              </thead>
              <tbody>
                {block.rows.map((row, at) => (
                  <tr key={at}>
                    {row.map((cell, column) => (
                      <td
                        key={column}
                        style={{ textAlign: block.align[column] || undefined }}
                      >
                        <Inline nodes={cell} />
                      </td>
                    ))}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        );
      case "paragraph":
        return (
          <p key={index}>
            <Inline nodes={block.inline} />
          </p>
        );
    }
  });
}

// Model text is rendered as React text nodes. Raw HTML is never interpreted.
export function Markdown({ text }: { text: string }) {
  const blocks = useMemo(() => parseMarkdown(text), [text]);
  return (
    <div className="markdown">
      <Blocks blocks={blocks} />
    </div>
  );
}

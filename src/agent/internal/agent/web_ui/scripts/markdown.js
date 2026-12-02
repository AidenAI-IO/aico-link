// Compatibility DOM renderer. The typed parser is built into conversation_projection.js.
function renderMarkdown(container, text) {
    appendMarkdownBlocks(container, parseMarkdown(text));
}

function appendMarkdownBlocks(parent, blocks) {
    blocks.forEach(function(block) {
        parent.appendChild(createMarkdownBlock(block));
    });
}

function createMarkdownBlock(block) {
    let node;
    switch (block.type) {
    case 'heading':
        node = document.createElement('h' + block.level);
        appendMarkdownInline(node, block.inline);
        return node;
    case 'code': {
        node = document.createElement('pre');
        const code = document.createElement('code');
        code.textContent = block.text;
        if (block.lang) node.dataset.lang = block.lang;
        node.appendChild(code);
        return node;
    }
    case 'quote':
        node = document.createElement('blockquote');
        appendMarkdownBlocks(node, block.blocks);
        return node;
    case 'rule':
        return document.createElement('hr');
    case 'list':
        node = document.createElement(block.ordered ? 'ol' : 'ul');
        if (block.ordered && block.start !== 1) node.start = block.start;
        block.items.forEach(function(item) {
            const li = document.createElement('li');
            // A one-paragraph item stays tight, without a <p> wrapper.
            if (item.length === 1 && item[0].type === 'paragraph') appendMarkdownInline(li, item[0].inline);
            else appendMarkdownBlocks(li, item);
            node.appendChild(li);
        });
        return node;
    case 'table': {
        node = document.createElement('div');
        node.className = 'md-table';
        const table = document.createElement('table');
        const appendRow = function(section, cells, tag) {
            const tr = document.createElement('tr');
            cells.forEach(function(cell, column) {
                const td = document.createElement(tag);
                if (block.align[column]) td.style.textAlign = block.align[column];
                appendMarkdownInline(td, cell);
                tr.appendChild(td);
            });
            section.appendChild(tr);
        };
        const head = document.createElement('thead');
        appendRow(head, block.header, 'th');
        table.appendChild(head);
        if (block.rows.length) {
            const body = document.createElement('tbody');
            block.rows.forEach(row => appendRow(body, row, 'td'));
            table.appendChild(body);
        }
        node.appendChild(table);
        return node;
    }
    default:
        node = document.createElement('p');
        appendMarkdownInline(node, block.inline);
        return node;
    }
}

const mdInlineTags = {strong: 'strong', em: 'em', del: 'del'};

function appendMarkdownInline(parent, nodes) {
    nodes.forEach(function(item) {
        if (item.type === 'text') {
            parent.appendChild(document.createTextNode(item.text));
        } else if (item.type === 'break') {
            parent.appendChild(document.createElement('br'));
        } else if (item.type === 'code') {
            const code = document.createElement('code');
            code.textContent = item.text;
            parent.appendChild(code);
        } else if (item.type === 'link') {
            const link = document.createElement('a');
            link.href = item.href;
            if (typeof isSharedFileURL === 'function' && isSharedFileURL(item.href)) {
                // shared_links.js previews these on hover and opens them on click.
                link.href = safeSharedURL(item.href);
                link.className = 'shared-file-link';
                link.target = '_blank';
                link.rel = 'noopener';
            } else if (/^https?:/i.test(item.href)) {
                link.target = '_blank';
                link.rel = 'noopener noreferrer';
            }
            appendMarkdownInline(link, item.children);
            parent.appendChild(link);
        } else if (mdInlineTags[item.type]) {
            const element = document.createElement(mdInlineTags[item.type]);
            appendMarkdownInline(element, item.children);
            parent.appendChild(element);
        }
    });
}

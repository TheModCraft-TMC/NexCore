export const sync = {paths: () => [{src: "public", dest: "."}]};
export const server = {
    cmd: (_, p) => ({cmd: "npx", args: ["serve", "public", "-l", String(p)], env: {}}),
    readyString: "accepting connections"
};
export const cache = {"/": {control: "public, max-age=0, must-revalidate", etag: true, nginxBlock: "html_pages"}};
export const routes = {strategy: "static-first", types: {static: {match: "try_files", fallback: "framework"}}};

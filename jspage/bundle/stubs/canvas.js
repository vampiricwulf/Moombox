// @napi-rs/canvas, which jsdom draws with if it is installed. This is how Node
// answers when it is not.
throw Object.assign(new Error("no canvas"), { code: "MODULE_NOT_FOUND" });

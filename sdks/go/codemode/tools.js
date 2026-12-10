// Capture the RPC bridge before handing control to the script. Limit calls
// before they enter the engine's asynchronous host queue.
(names, maxCalls) => {
    const rpc = host.rpc;
    delete globalThis.host;
    const tools = Object.create(null);
    let issued = 0;
    for (const name of names) {
        tools[name] = async (args = {}) => {
            if (issued >= maxCalls) throw new Error("codemode tool call limit reached");
            issued++;
            return rpc(name, args);
        };
    }
    Object.defineProperty(globalThis, "tools", {value: Object.freeze(tools)});
}

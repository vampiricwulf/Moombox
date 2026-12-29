// node:os. navigator.hardwareConcurrency counts these processors.
module.exports = { cpus: () => new Array(8).fill({}), availableParallelism: () => 8 };

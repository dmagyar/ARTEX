import packageJson from "../../package.json";

const currentYear = new Date().getFullYear();

export const APP_CONFIG = {
  name: "BRTEX",
  version: packageJson.version,
  copyright: `© ${currentYear}, BRTEX.`,
  meta: {
    title: "BRTEX: Autonomous Penetration Testing Console",
    description: "LLM Driver-Based Autonomous Penetration Testing System Console",
  },
};

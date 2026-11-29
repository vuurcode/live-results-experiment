/** Ports for the e2e stack; different from the dev stack so both can run side by side. */
export const MOCK_PORT = 18080;
export const BACKEND_PORT = 15000;
export const DTS_PORT = 15002;
export const DTS_WEB_PORT = 14201;
export const DTS_ADMIN_WEB_PORT = 14202;
export const WEB_PORT = 14200;
export const MOCK_URL = `http://localhost:${MOCK_PORT}`;
/** The key of the e2e backend that lets a test push a marathon. */
export const MARATHON_KEY = 'e2e-marathon-key';

import { migrate } from './index.js';

await migrate(process.env.DATABASE_URL ?? 'postgres://dticket:dticket@localhost:5432/dticket');

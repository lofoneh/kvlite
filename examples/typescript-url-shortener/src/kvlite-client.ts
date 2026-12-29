import { createClient } from 'redis';
import { config } from './config';

/**
 * kvlite speaks the Redis protocol, so this uses the official Redis client.
 */
function newClient() {
  const client = createClient({
    socket: {
      host: config.kvlite.host,
      port: config.kvlite.port,
      connectTimeout: config.kvlite.connectionTimeout,
    },
    password: config.kvlite.password,
    // While kvlite is down, fail requests at once instead of keeping them
    // waiting. The client reconnects on its own.
    disableOfflineQueue: true,
  });
  client.on('error', (error) => console.error('kvlite:', error.message || error));
  return client;
}

export type KVLiteClient = ReturnType<typeof newClient>;

let client: KVLiteClient | null = null;

/**
 * Returns the client shared by the whole process. One connection is enough,
 * because the client sends concurrent commands together.
 */
export async function getKVLiteClient(): Promise<KVLiteClient> {
  if (!client) {
    client = newClient();
    await client.connect();
  }
  return client;
}

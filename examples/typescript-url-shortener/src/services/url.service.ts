import { getKVLiteClient } from '../kvlite-client';
import { config } from '../config';
import {
  UrlMapping,
  CreateUrlRequest,
  CreateUrlResponse,
  UrlStats,
} from '../types';
import { generateShortCode, isValidShortCode, isValidUrl } from '../utils/shortcode';

/**
 * URL shortening service
 * Demonstrates kvlite patterns: SET with NX and EX, SETEX, GET, DEL, INCR, TTL
 */
export class UrlService {

  /**
   * Create a shortened URL
   */
  async createShortUrl(request: CreateUrlRequest): Promise<CreateUrlResponse> {
    const client = await getKVLiteClient();

    // Validate URL
    if (!isValidUrl(request.url)) {
      throw new Error('Invalid URL. Must be http or https.');
    }

    // Calculate TTL
    const ttl = request.expiresIn
      ? Math.min(request.expiresIn, config.shortener.maxTtl)
      : config.shortener.defaultTtl;
    const now = Date.now();

    // Stores the URL mapping, unless the code is already in use. NX makes this
    // one step, so two requests can't get the same code.
    const claim = async (code: string): Promise<boolean> => {
      const mapping: UrlMapping = {
        shortCode: code,
        longUrl: request.url,
        createdAt: new Date(now).toISOString(),
        expiresAt: new Date(now + ttl * 1000).toISOString(),
      };
      const reply = await client.set(`url:${code}`, JSON.stringify(mapping), {
        condition: 'NX',
        expiration: { type: 'EX', value: ttl },
      });
      return reply === 'OK';
    };

    let shortCode: string;
    if (request.customCode) {
      shortCode = request.customCode;
      if (!isValidShortCode(shortCode)) {
        throw new Error('Invalid custom code. Must be 3-20 alphanumeric characters.');
      }
      if (!(await claim(shortCode))) {
        throw new Error('Custom code already in use');
      }
    } else {
      do {
        shortCode = generateShortCode();
      } while (!(await claim(shortCode)));
    }

    // The click counter expires together with the mapping
    await client.setEx(`clicks:${shortCode}`, ttl, '0');
    return {
      shortCode,
      shortUrl: `${config.baseUrl}/${shortCode}`,
      longUrl: request.url,
      expiresIn: ttl,
    };
  }

  /**
   * Get long URL by short code (for redirect)
   * Increments click counter atomically
   */
  async getLongUrl(shortCode: string): Promise<string | null> {
    const client = await getKVLiteClient();

    const urlKey = `url:${shortCode}`;
    const data = await client.get(urlKey);

    if (!data) {
      return null;
    }

    try {
      const mapping: UrlMapping = JSON.parse(data);

      // Increment click counter (fire and forget)
      client.incr(`clicks:${shortCode}`).catch(() => {});

      return mapping.longUrl;
    } catch {
      return null;
    }
  }

  /**
   * Get statistics for a short URL
   */
  async getStats(shortCode: string): Promise<UrlStats | null> {
    const client = await getKVLiteClient();

    const urlKey = `url:${shortCode}`;
    const data = await client.get(urlKey);

    if (!data) {
      return null;
    }

    try {
      const mapping: UrlMapping = JSON.parse(data);

      // Get click count
      const clicksStr = await client.get(`clicks:${shortCode}`);
      const clicks = clicksStr ? parseInt(clicksStr, 10) : 0;

      // Get TTL remaining
      const ttlRemaining = await client.ttl(urlKey);

      return {
        shortCode,
        longUrl: mapping.longUrl,
        clicks,
        createdAt: mapping.createdAt,
        ttlRemaining,
      };
    } catch {
      return null;
    }
  }

  /**
   * Delete a short URL
   */
  async deleteUrl(shortCode: string): Promise<boolean> {
    const client = await getKVLiteClient();

    await client.del(`clicks:${shortCode}`);
    return (await client.del(`url:${shortCode}`)) === 1;
  }
}

export const urlService = new UrlService();

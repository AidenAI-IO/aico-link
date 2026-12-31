// Compiled into the development test target only. WDA itself stays on loopback.
// The paired host atomically publishes one JSON request at a time in our sandbox.
#import <Foundation/Foundation.h>

static BOOL AicoStartWDAChannel(void)
{
  NSString *channel = NSProcessInfo.processInfo.environment[@"AICO_WDA_CHANNEL"];
  if (![NSProcessInfo.processInfo.environment[@"USE_IP"] isEqualToString:@"127.0.0.1"] ||
      !channel || ![[NSUUID alloc] initWithUUIDString:channel]) {
    return NO;
  }
  NSString *directory = [NSTemporaryDirectory() stringByAppendingPathComponent:channel];
  NSFileManager *files = NSFileManager.defaultManager;
  if (![files createDirectoryAtPath:directory withIntermediateDirectories:NO attributes:nil error:nil]) {
    return NO;
  }
  NSString *inbox = [directory stringByAppendingPathComponent:@"request"];
  NSString *outbox = [directory stringByAppendingPathComponent:@"response"];
  NSURLSessionConfiguration *config = NSURLSessionConfiguration.ephemeralSessionConfiguration;
  config.URLCache = nil;
  config.timeoutIntervalForResource = 25;
  NSURLSession *session = [NSURLSession sessionWithConfiguration:config];
  dispatch_queue_t queue = dispatch_queue_create("io.aiden.wda.channel", DISPATCH_QUEUE_SERIAL);
  // ARC otherwise releases the source when this function returns.
  static dispatch_source_t timer;
  timer = dispatch_source_create(DISPATCH_SOURCE_TYPE_TIMER, 0, 0, queue);
  dispatch_source_set_timer(timer, DISPATCH_TIME_NOW, 50 * NSEC_PER_MSEC, 10 * NSEC_PER_MSEC);
  __block BOOL busy = NO;
  __block NSDate *lastRequest = NSDate.date;
  dispatch_source_set_event_handler(timer, ^{
    if (busy) {
      return;
    }
    // Expire any unread screenshot if the host disconnected mid-request.
    if ([files fileExistsAtPath:outbox] && -lastRequest.timeIntervalSinceNow > 60) {
      [files removeItemAtPath:outbox error:nil];
    }
    if (![files fileExistsAtPath:inbox]) {
      return;
    }
    NSData *data = [NSData dataWithContentsOfFile:inbox];
    if (!data || ![files removeItemAtPath:inbox error:nil]) {
      return;
    }
    lastRequest = NSDate.date;
    NSDictionary *command = [NSJSONSerialization JSONObjectWithData:data options:(NSJSONReadingOptions)0 error:nil];
    if (![command isKindOfClass:NSDictionary.class]) {
      return;
    }
    NSString *path = command[@"path"];
    NSString *method = command[@"method"];
    if (![path isKindOfClass:NSString.class] || ![path hasPrefix:@"/"] ||
        !([method isEqual:@"GET"] || [method isEqual:@"POST"])) {
      return;
    }
    NSURL *url = [NSURL URLWithString:[@"http://127.0.0.1:8100" stringByAppendingString:path]];
    if (!url) {
      return;
    }
    NSMutableURLRequest *request = [NSMutableURLRequest requestWithURL:url];
    request.HTTPMethod = method;
    NSDictionary *payload = command[@"body"];
    if ([payload isKindOfClass:NSDictionary.class]) {
      [request setValue:@"application/json" forHTTPHeaderField:@"Content-Type"];
      request.HTTPBody = [NSJSONSerialization dataWithJSONObject:payload options:(NSJSONWritingOptions)0 error:nil];
    }
    busy = YES;
    [[session dataTaskWithRequest:request completionHandler:^(NSData *body, NSURLResponse *response, NSError *error) {
      dispatch_async(queue, ^{
        NSData *reply = error || body.length == 0 ? [@"{}" dataUsingEncoding:NSUTF8StringEncoding] : body;
        [reply writeToFile:outbox atomically:YES];
        busy = NO;
      });
    }] resume];
  });
  dispatch_resume(timer);
  return YES;
}

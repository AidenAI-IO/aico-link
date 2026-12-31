// Included only in the copied Appium WDA 16.15.3 wireless runner.
// FBAlert caches a single snapshot for the lifetime of the instance.
#import "FBXCElementSnapshot.h"
#import "XCUIDevice+FBHelpers.h"

NS_ASSUME_NONNULL_BEGIN

@interface FBAlert (AicoSnapshotAccess)
- (nullable id<FBXCElementSnapshot>)alertSnapshot;
+ (NSArray<id<FBXCElementSnapshot>> *)fb_buttonSnapshotsInSnapshot:(id<FBXCElementSnapshot>)snapshot;
@end

@interface FBAlertViewCommands (AicoSnapshot)
+ (id<FBResponsePayload>)aicoReadAlert:(FBRouteRequest *)request;
@end

@implementation FBAlertViewCommands (AicoSnapshot)
+ (id<FBResponsePayload>)aicoReadAlert:(FBRouteRequest *)request
{
  if (XCUIDevice.sharedDevice.fb_isScreenLocked) {
    return FBResponseWithObject(@{@"locked": @YES});
  }
  XCUIApplication *app = request.session.activeApplication ?: XCUIApplication.fb_activeApplication;
  FBAlert *alert = [FBAlert alertWithApplication:app];
  if (!alert.isPresent) {
    return FBResponseWithObject(@{@"locked": @NO, @"present": @NO});
  }
  id<FBXCElementSnapshot> snapshot = alert.alertSnapshot;
  NSString *text = alert.text;
  if (!snapshot || !text) {
    return FBResponseWithStatus([FBCommandStatus unknownErrorWithMessage:@"Incomplete alert snapshot" traceback:nil]);
  }
  NSMutableArray *buttons = [NSMutableArray array];
  NSMutableSet *seen = [NSMutableSet set];
  for (id<FBXCElementSnapshot> button in [FBAlert fb_buttonSnapshotsInSnapshot:snapshot]) {
    NSString *label = button.label;
    if (!label.length) {
      continue;
    }
    // iOS can expose the precision toggle twice. Never merge by label alone.
    if (snapshot.elementType == XCUIElementTypeAlert && !CGRectIsEmpty(button.frame)) {
      NSArray *identity = @[label, button.identifier ?: @"", [NSValue valueWithCGRect:button.frame]];
      if ([seen containsObject:identity]) {
        continue;
      }
      [seen addObject:identity];
    }
    [buttons addObject:label];
  }
  return FBResponseWithObject(@{@"locked": @NO, @"present": @YES, @"text": text, @"buttons": buttons});
}
@end

NS_ASSUME_NONNULL_END
